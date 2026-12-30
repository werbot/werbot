# pgslow

`libpg_query.so` and `memory.wasm` are copies of the files in `internal/wasm` of
[go-pgquery](https://github.com/wasilibs/go-pgquery), where no other module can
embed them. `LICENSE` and `NOTICE.txt` come from the same place. Nothing is changed.

| | |
|---|---|
| go-pgquery | v0.0.0-20261106060434-4301e51f8dbf |
| sha256 of `libpg_query.so` | `8cdc5236e2f89d1daef3728297ecf028cd68ef6fe2c6a4bfebf8094588b8c83b` |
| sha256 of `memory.wasm` | `e8742208966f8e41c9e692ce44cec83574a4c314f7f1d31b504ed5ce8dafc542` |

After an update of go-pgquery in `go.mod`, copy them again from this directory and
write the new version and sums above. `TestSameParser` fails until then.

```bash
dir=$(go list -m -f '{{.Dir}}' github.com/wasilibs/go-pgquery)
install -m 644 "$dir"/internal/wasm/{libpg_query.so,memory.wasm} "$dir"/{LICENSE,NOTICE.txt} .
shasum -a 256 libpg_query.so memory.wasm
```
