package shellclass

import (
	"slices"
	"strings"
)

var (
	// fileless are programs of the class table without a path role that take no files, and
	// cd, which the walk follows.
	fileless = strings.Fields("cd echo printf true false : sleep id uname whoami w ps top free uptime netstat pidof kill killall tr " +
		"printenv reboot shutdown poweroff halt")
	// fileReaders are those that only read what they name: an absolute path of theirs is
	// checked as the read it is. kubectl runs `test -d <target>` before it copies there.
	fileReaders = strings.Fields("test df lsblk")
	// fileOptions are the options of programs with a path role that name a file, or a list
	// of files, which the role does not tell; to teach it would change what a host decides.
	fileOptions = map[string]string{
		"wc": "--files0-from", "du": "--files0-from", "sort": "--files0-from", "file": "-f --files-from -m --magic-file",
		"md5sum": "-c --check", "sha256sum": "-c --check", "diff": "--from-file --to-file",
		"less": "-k --lesskey-file --lesskey-src -t --tag -T --tag-file", "jq": "-L --library-path --run-tests", "install": "--strip-program",
		"vi": viOptions, "vim": viOptions, "nano": "--backupdir --operatingdir --rcfile",
		"tar": "-T --files-from -N --newer --newer-mtime --after-date --index-file --volno-file " +
			"--add-file --owner-map --group-map",
		"scp": "-i -F -o -S",
		"rsync": "--files-from --exclude-from --include-from --password-file --backup-dir -T --temp-dir --compare-dest " +
			"--link-dest --copy-dest --partial-dir --write-batch --only-write-batch --read-batch " +
			"-f --filter --early-input",
	}
	// checkSpecs are the options of the programs whose path role is a function.
	checkSpecs = map[string]optSpec{"tar": tarSpec, "scp": scpSpec, "rsync": rsyncSpec}
	// findFiles are the primaries of find that name a file; every -newer* does too.
	findFiles = []string{"-anewer", "-cnewer", "-samefile", "-files0-from"}
	// programFiles are the words of an awk or jq program that make it read a file it names.
	programFiles = map[string][]string{"awk": {"ARGV", "SYMTAB"}, "jq": {"import", "include", "modulemeta"}}
)

// viOptions: -c and --cmd run a command of the editor, which may name any file.
const viOptions = "-S -s -u -U -w -W -i -c --cmd"

// hidesFile reports a command whose arguments may name a file the path walk does not
// see. Of a program with a class but no path role nobody knows what its arguments are;
// one without a class is opaque already.
func (c *Classifier) hidesFile(name string, args []word) bool {
	if !args[0].plain() {
		return false
	}
	if r, ok := pathRoles[name]; ok {
		return c.roleHides(name, r, args)
	}
	if slices.Contains(fileless, name) || !c.knows(name, args) {
		return false
	}
	reads := slices.Contains(fileReaders, name)
	return slices.ContainsFunc(args[1:], func(a word) bool {
		return mayNameFile(a.text) && (!reads || !strings.HasPrefix(a.text, "/"))
	})
}

// roleHides is hidesFile of a program with the path role r: a file in an option the
// role does not know, or in a script.
func (c *Classifier) roleHides(name string, r pathRole, args []word) bool {
	if programReads(name, args[1:]) {
		return true
	}
	switch name {
	case "find":
		return slices.ContainsFunc(args[1:], func(a word) bool {
			return slices.Contains(findFiles, a.text) || strings.HasPrefix(a.text, "-newer")
		})
	case "awk":
		return awk(c, args, "", 0)&opaque != 0
	case "sed":
		return sed(c, args, "", 0)&opaque != 0 || sedReads(args)
	case "bash", "sh", "zsh", "dash", "ksh":
		_, script := shellCommand(args[1:])
		return !script && slices.ContainsFunc(args[1:], func(a word) bool { return mayNameFile(a.text) })
	}
	return optionHides(name, r, args)
}

// optionHides is roleHides for the options of a program (fileOptions).
func optionHides(name string, r pathRole, args []word) bool {
	spec, rest := r.spec, args[1:]
	if s, ok := checkSpecs[name]; ok {
		spec = s
	}
	if name == "tar" {
		rest, _ = tarArgs(rest) // nil: the walk is unresolved
	}
	opts, _, _ := scanRole(rest, spec)
	return hasOpt(opts, strings.Fields(fileOptions[name])) || (name == "tar" && lateFolder(rest))
}

// lateFolder reports a tar command with a name before a -C, which holds only for the
// names after it; the walk takes it for all of them.
func lateFolder(args []word) bool {
	_, names, _ := scanOpts(fullLongs(args, tarSpec), tarSpec, true)
	opts, _, _ := scanRole(names, tarSpec)
	return hasOpt(opts, []string{"-C", "--directory"})
}

// programReads reports an argument with one of the programFiles of name. An absolute
// path is no jq program, but /x/{…} is one of awk.
func programReads(name string, args []word) bool {
	return slices.ContainsFunc(args, func(a word) bool {
		return (name == "awk" || !strings.HasPrefix(a.text, "/")) &&
			slices.ContainsFunc(programFiles[name], func(w string) bool { return strings.Contains(a.text, w) })
	})
}

// knows reports a program whose class comes from the table or a class rule.
func (c *Classifier) knows(name string, args []word) bool {
	if _, listed := rules[name]; listed || strings.HasPrefix(name, "mkfs.") {
		return true
	}
	_, ruled := c.match(name, args)
	return ruled
}

// mayNameFile reports an argument that is not "-" and not an option without a value; a
// cluster of short options may be one with its value.
func mayNameFile(t string) bool {
	switch {
	case strings.HasPrefix(t, "--"):
		return strings.Contains(t, "=")
	case strings.HasPrefix(t, "-"):
		return len(t) > 2
	}
	return true
}
