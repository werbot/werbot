package redis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMaskArgs(t *testing.T) {
	for in, want := range map[string]string{ //nolint:gosec // fake values, no credentials
		`AUTH u p`:                                   `AUTH [masked] [masked]`,
		`auth p`:                                     `auth [masked]`,
		`HELLO 3 AUTH u p SETNAME n`:                 `HELLO 3 AUTH [masked] [masked] SETNAME n`,
		`hello 3 setname n auth u p`:                 `hello 3 setname n auth [masked] [masked]`,
		`HELLO 3 SETNAME auth AUTH u p`:              `HELLO 3 SETNAME auth AUTH [masked] [masked]`,
		`HELLO 3 AUTH u`:                             `HELLO 3 AUTH [masked]`,
		`HELLO AUTH u p`:                             `HELLO AUTH [masked] [masked]`,
		`HELLO 3 BOGUS u p`:                          `HELLO 3 [masked] [masked] [masked]`,
		`HELLO 3`:                                    `HELLO 3`,
		`ACL SETUSER bob on >pw #h`:                  `ACL SETUSER bob on [masked] [masked]`,
		`acl setuser bob <pw !h ~k* +get`:            `acl setuser bob [masked] [masked] ~k* +get`,
		`ACL GETUSER bob`:                            `ACL GETUSER bob`,
		`ACL SETUSER bob "(>pw ~k)" "(~a* +get)"`:    `ACL SETUSER bob [masked] "(~a* +get)"`,
		`CONFIG SET requirepass x`:                   `CONFIG SET requirepass [masked]`,
		`config set maxmemory 1 masterauth y`:        `config set maxmemory 1 masterauth [masked]`,
		`CONFIG SET tls-key-file-PASS z`:             `CONFIG SET tls-key-file-PASS [masked]`,
		`CONFIG SET maxmemory 1`:                     `CONFIG SET maxmemory 1`,
		`CONFIG GET requirepass`:                     `CONFIG GET requirepass`,
		`MIGRATE h 6379 k 0 10 AUTH pw`:              `MIGRATE h 6379 k 0 10 AUTH [masked]`,
		`MIGRATE h 6379 "" 0 10 AUTH2 u pw KEYS a`:   `MIGRATE h 6379 "" 0 10 AUTH2 [masked] [masked] KEYS a`,
		`MIGRATE h 6379 "" 0 10 KEYS auth b`:         `MIGRATE h 6379 "" 0 10 KEYS auth [masked]`,
		`MIGRATE h 6379 "" AUTH 10 AUTH pw`:          `MIGRATE h 6379 "" AUTH [masked] AUTH [masked]`,
		`MIGRATE h 6379 "" 0 AUTH AUTH pw`:           `MIGRATE h 6379 "" 0 AUTH [masked] [masked]`,
		`MIGRATE h 6379 "" AUTH2 10 AUTH2 u pw`:      `MIGRATE h 6379 "" AUTH2 [masked] [masked] [masked] [masked]`,
		`MIGRATE h 6379 "" 0 AUTH2 AUTH2 u pw`:       `MIGRATE h 6379 "" 0 AUTH2 [masked] [masked] [masked]`,
		`MIGRATE h 6379 "" 0 10 AUTH KEYS AUTH2 u p`: `MIGRATE h 6379 "" 0 10 AUTH [masked] AUTH2 [masked] [masked]`,
		`MIGRATE auth pw`:                            `MIGRATE auth [masked]`,
		`GET k`:                                      `GET k`,
		`AUTH`:                                       `AUTH`,
	} {
		args, err := SplitArgs(in)
		require.NoError(t, err)
		orig := FormatArgs(args)
		assert.Equal(t, want, FormatArgs(MaskArgs(args)), in)
		assert.Equal(t, orig, FormatArgs(args), "MaskArgs leaves its input unchanged")
	}
}
