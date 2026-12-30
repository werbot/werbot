// Package pgslow is the PostgreSQL parser of go-pgquery in a form that can be
// stopped: its compiled loops look at the context, so a deadline and the
// garbage collector reach a parse that runs. That makes it about five times
// slower. Every text gets a memory of its own, at most MemoryLimit.
package pgslow

import (
	"context"
	_ "embed"
	"encoding/binary"
	"errors"
	"log/slog"
	"sync"

	pgq "github.com/pganalyze/pg_query_go/v6"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/wasilibs/wazero-helpers/allocator"
	"google.golang.org/protobuf/proto"

	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// MemoryLimit bounds the memory of one Parser; a text that needs more fails.
const MemoryLimit = sqlclass.DearMemory

const wasmPage = 64 << 10

//go:embed libpg_query.so
var library []byte

// memory is a module that only exports the memory the library imports.
//
//go:embed memory.wasm
var memory []byte

var errResult = errors.New("pgslow: the parser returned no result")

// The library is compiled at the first New.
var (
	once     sync.Once
	ready    = make(chan struct{}) // closed when compiled and errForm are set
	compiled *form
	errForm  error
)

type form struct {
	rt       wazero.Runtime
	lib, mem wazero.CompiledModule
}

func start() {
	defer close(ready)
	if compiled, errForm = compile(); errForm != nil {
		slog.Error("stoppable sql parser not compiled", "error", errForm)
	}
}

func compile() (*form, error) {
	ctx := context.Background()
	f := &form{rt: wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig().
		WithCloseOnContextDone(true).
		WithMemoryLimitPages(MemoryLimit/wasmPage).
		WithCoreFeatures(api.CoreFeaturesV2|experimental.CoreFeaturesThreads|experimental.CoreFeaturesExceptionHandling))}
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, f.rt); err != nil {
		return nil, err
	}
	var err error
	if f.lib, err = f.rt.CompileModule(ctx, library); err != nil {
		return nil, err
	}
	f.mem, err = f.rt.CompileModule(ctx, memory)
	return f, err
}

// Parser is one instance of the library. What a stopped or failed call leaves
// behind goes with its memory at Close.
type Parser struct{ mem, mod api.Module }

// New makes a Parser. The first call compiles the library, which takes a
// second or two: New waits for that until ctx ends.
func New(ctx context.Context) (*Parser, error) {
	once.Do(func() { go start() })
	select {
	case <-ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if errForm != nil {
		return nil, errForm
	}
	return compiled.parser()
}

func (f *form) parser() (*Parser, error) {
	// The library shares its memory between threads, so the memory must not move.
	ctx := experimental.WithMemoryAllocator(context.Background(), allocator.NewNonMoving())
	mem, err := f.rt.InstantiateModule(ctx, f.mem, wazero.NewModuleConfig().WithName(""))
	if err != nil {
		return nil, err
	}
	ctx = experimental.WithImportResolver(ctx, func(name string) api.Module {
		if name == "env" {
			return mem
		}
		return nil // the runtime knows the others
	})
	p := &Parser{mem: mem}
	p.mod, err = f.rt.InstantiateModule(ctx, f.lib, wazero.NewModuleConfig().WithSysNanotime().WithName("").WithStartFunctions("_initialize"))
	if err == nil {
		_, err = p.mod.ExportedFunction("pg_query_init").Call(ctx)
	}
	if err != nil {
		p.Close()
		return nil, err
	}
	return p, nil
}

// Close gives the memory of p back.
func (p *Parser) Close() {
	if p.mod != nil {
		_ = p.mod.Close(context.Background())
	}
	_ = p.mem.Close(context.Background())
}

// Scan returns the tokens of sql.
func (p *Parser) Scan(ctx context.Context, sql string) (*pgq.ScanResult, error) {
	res := &pgq.ScanResult{}
	return res, p.call(ctx, "pg_query_scan", sql, res)
}

// Parse returns the tree of sql.
func (p *Parser) Parse(ctx context.Context, sql string) (*pgq.ParseResult, error) {
	res := &pgq.ParseResult{}
	return res, p.call(ctx, "pg_query_parse_protobuf", sql, res)
}

// call runs the function name(result, sql) of the library, whose result is
// {length, data, stderr, error}, four words. It frees nothing: Close does.
func (p *Parser) call(ctx context.Context, name, sql string, res proto.Message) error {
	const words = 16
	ptr, err := p.mod.ExportedFunction("malloc").Call(ctx, uint64(words+len(sql)+1))
	if err != nil {
		return err
	}
	out, mem := api.DecodeU32(ptr[0]), p.mod.Memory()
	if out == 0 || !mem.WriteString(out+words, sql) || !mem.WriteByte(out+words+uint32(len(sql)), 0) { //nolint:gosec // sqlclass.MaxText bounds sql
		return errResult
	}
	if _, err := p.mod.ExportedFunction(name).Call(ctx, uint64(out), uint64(out+words)); err != nil {
		return err
	}
	b, ok := mem.Read(out, words)
	if !ok || binary.LittleEndian.Uint32(b[12:]) != 0 { // the text is no SQL, or needs too much memory
		return errResult
	}
	data, ok := mem.Read(binary.LittleEndian.Uint32(b[4:]), binary.LittleEndian.Uint32(b))
	if !ok {
		return errResult
	}
	return proto.Unmarshal(data, res)
}
