package shellclass

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// placelessRules have a rule of each effect for each access, on /srv.
var placelessRules = []PathRule{
	{ID: "deny-any", Globs: []string{"/srv/**"}, Access: AccessAny, Effect: EffectDeny},
	{ID: "deny-read", Globs: []string{"/srv/**"}, Access: AccessRead, Effect: EffectDeny},
	{ID: "deny-write", Globs: []string{"/srv/**"}, Access: AccessWrite, Effect: EffectDeny},
	{ID: "ask-any", Globs: []string{"/srv/**"}, Access: AccessAny, Effect: EffectApproval},
	{ID: "only-any", Globs: []string{"/srv/**"}, Access: AccessAny, Effect: EffectOnly},
	{ID: "only-read", Globs: []string{"/srv/**"}, Access: AccessRead, Effect: EffectOnly},
	{ID: "only-write", Globs: []string{"/srv/**"}, Access: AccessWrite, Effect: EffectOnly},
}

// Without a known home and working folder a path that depends on them meets
// every rule of its access, one that cannot be computed meets every rule, and an
// absolute one is checked as anywhere else.
func TestAnalyzePlaceless(t *testing.T) {
	var (
		readHits, readOut   = []string{"ask-any", "deny-any", "deny-read"}, []string{"only-any", "only-read"}
		writeHits, writeOut = []string{"ask-any", "deny-any", "deny-write"}, []string{"only-any", "only-write"}
		allHits, allOut     = []string{"ask-any", "deny-any", "deny-read", "deny-write"}, []string{"only-any", "only-read", "only-write"}
	)
	c, err := New(nil)
	require.NoError(t, err)
	set := CompilePaths(placelessRules)
	for _, tc := range []struct {
		command       string
		classes       []Class
		paths         []string
		hits, outside []string
	}{
		{"cat /etc/hosts", []Class{Read}, []string{"/etc/hosts"}, nil, readOut},
		{"cat /srv/a", []Class{Read}, []string{"/srv/a"}, readHits, nil},
		{"rm /srv/a", []Class{Write}, []string{"/srv/a"}, writeHits, nil},
		{"id", []Class{Read}, nil, nil, nil},
		{"ls /srv", []Class{Read}, []string{"/srv"}, readHits, nil},

		{"cat notes", []Class{Opaque, Read}, nil, readHits, readOut},
		{"cat ~/notes", []Class{Opaque, Read}, nil, readHits, readOut},
		{"cat '~/notes'", []Class{Opaque, Read}, nil, readHits, readOut},
		{"touch notes", []Class{Opaque, Write}, nil, writeHits, writeOut},
		{"cp /srv/a notes", []Class{Opaque, Write}, []string{"/srv/a"}, allHits, writeOut},
		{"ls", []Class{Opaque, Read}, nil, readHits, readOut},
		{"pwd", []Class{Opaque, Read}, nil, readHits, readOut},
		{"tar cf - data", []Class{Opaque, Write}, nil, readHits, readOut},
		{"tar -xmf -", []Class{Opaque, Write}, nil, writeHits, writeOut},
		{"tar -xmf - -C data", []Class{Opaque, Write}, nil, writeHits, writeOut},
		{"tar -xmf - -C /srv/in", []Class{Write}, []string{"/srv/in/**"}, writeHits, nil},
		{"./run", []Class{Opaque}, nil, readHits, readOut},
		{"sh -c 'cd && cat a'", []Class{Opaque, Read}, nil, readHits, readOut},
		{"sh -c 'cd /srv && cat a'", []Class{Read}, []string{"/srv/a"}, readHits, nil},

		{"cat ../a", []Class{Opaque, Read}, nil, allHits, allOut},
		{"cat ~bob/a", []Class{Opaque, Read}, nil, allHits, allOut},
		{"cat $F", []Class{Opaque, Read}, nil, allHits, allOut},
		{"if", []Class{Opaque}, nil, allHits, allOut},

		{"curl http://db.internal/", []Class{Egress, Opaque}, nil, allHits, allOut},
		{"curl -o /srv/x http://localhost/", []Class{Opaque, Write}, []string{"/srv/x"}, allHits, allOut}, // read or written: nobody knows
		{"date", []Class{Read}, nil, nil, nil},
		{"test -d /srv/a", []Class{Read}, []string{"/srv/a"}, readHits, nil},
		{"mkfs.ext4 a", []Class{Destructive, Opaque}, nil, allHits, allOut},
		{"nohup sh -c 'for f in 1; do date -f a; done'", []Class{Opaque, Read}, nil, allHits, allOut},
	} {
		a, hits, outside := c.AnalyzePlaceless(tc.command, set)
		_, paths := a.Strings()
		assert.Equal(t, tc.classes, a.Classes, tc.command)
		assert.Equal(t, tc.paths, paths, tc.command)
		assert.Equal(t, tc.hits, hits, tc.command)
		assert.Equal(t, tc.outside, outside, tc.command)
	}
}

// A command that may name a file the path walk does not see meets every rule: one whose
// program has a class and no path role, or an option or script its role does not know.
func TestAnalyzePlacelessHidden(t *testing.T) {
	c, err := New([]Override{{Pattern: "myapp", Classes: []Class{Read}}})
	require.NoError(t, err)
	set := CompilePaths(placelessRules)
	all := len(placelessRules)
	for command, held := range map[string]bool{
		"curl -o a http://localhost/": true, "curl -oa http://localhost/": true, "curl -T a http://localhost/": true, "curl --output=a http://localhost/": true,
		"wget http://localhost/a": true, "date -f a": true, "date -fa": true, "date -r /tmp/a": true, "kubectl apply -f a": true, "crontab a": true, "lsof a": true, "git diff a": true, "test -f a": true,
		"df a": true, "hostname -F a": true, "/usr/bin/curl -T a http://localhost/": true, "myapp a": true, "find /tmp -exec date -f a ;": true,

		"wc --files0-from=a": true, "wc --files0=a": true, "du --files0-from a": true, "file -fa": true, "md5sum -c /tmp/a": true, "diff --from-file=a /tmp/b": true,
		"less -ka /tmp/b": true, "jq -L a . /tmp/b": true, "vi -c 'r a' /tmp/b": true, "tar cf - -T /tmp/a": true, "tar cNf a /tmp/a /tmp/b": true, "scp -i a /tmp/b h:/": true,
		"rsync --link-dest=a /tmp/b /tmp/c": true, "find /tmp -newer a": true, "find /tmp -files0-from a": true, "sed 'r a' /tmp/b": true, "sed 'w a' /tmp/b": true,
		"tar cf - secret -C /tmp": true, "tar cf - -C /tmp b secret -C/var c": true, "tar -c a --directory=/tmp": true, "tar -xf /tmp/a b -C /tmp": true,
		"tar cf - --add-file=a /tmp/b": true, "tar cf - --owner-map=a /tmp/b": true, "scp -o IdentityFile=a /tmp/b h:/": true, "install --strip-program=./a /tmp/b /tmp/c": true,
		"rsync -f 'merge a' /tmp/b /tmp/c": true, "rsync --early-input=a /tmp/b /tmp/c": true, "jq --run-tests a": true, "jq 'import \"a\" as a; a::b' /tmp/b": true,
		"jq -n 'include \"a\"; b'": true, "awk 'BEGIN {ARGV[1]=\"a\"} {print}' /tmp/b": true, "awk 'BEGIN {SYMTAB[\"x\"]=1} {print}' /tmp/b": true,
		`awk '/x/{ARGV[2]="secret";ARGC=3}{print}' /tmp/b`: true, `awk '/x/{SYMTAB["ARGC"]=3}{print}' /tmp/b`: true,
		`sh -c 'awk "/x/{ARGV[2]=\"secret\";ARGC=3}{print}" /tmp/b'`: true,
		"awk '{print > \"a\"}' /tmp/b":                               true,
		"sh a":                                                       true, "bash --rcfile a": true, "bash -O extglob a": true,

		"echo a b": false, "id bob": false, "kill 1": false, "ps aux": false, "uname -a": false, "sleep 5": false, "date -u": false, "date": false, "myapp -v": false,
		"wc -l /tmp/a": false, "file /tmp/a": false, "tar cf - /tmp/a": false, "tar -xmf - -C /tmp": false, "tar cf - -C /tmp a": false, "tar -C /tmp -cf - a b": false, "jq .a /srv2/include": false, "find /tmp -name a": false, "sed 's/a/r b/' /tmp/a": false,
		"sed '# r a' /tmp/a": false, "awk '{print $1}' /tmp/b": false, "awk '/x/{print}' /tmp/b": false, "sh": false, "bash -s": false, "sh -c 'cat /tmp/a'": false, "test -d /tmp/a": false, "df -h /tmp": false,
	} {
		_, hits, outside := c.AnalyzePlaceless(command, set)
		if held {
			assert.Len(t, append(hits, outside...), all, command)
		} else {
			assert.Empty(t, hits, command)
		}
	}
}
