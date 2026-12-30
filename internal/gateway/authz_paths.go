package gateway

import "github.com/werbot/werbot/internal/platform/shellclass"

// Analyze classifies command like the server's TestCommand, with the snapshot
// class rules and the host of the target resource, and lists the paths it
// touches from cwd ("~", "~/…" or absolute). No snapshot: opaque and unresolved.
func (p *Policy) Analyze(command, resourceHost, cwd string) shellclass.Analysis {
	if p == nil {
		return shellclass.Analysis{Classes: []shellclass.Class{shellclass.Opaque}, Unresolved: true}
	}
	return p.classifier.Analyze(command, resourceHost, cwd)
}

// patternBytes are the bytes of the class rule patterns of p (sqlclass.Long).
func (p *Policy) patternBytes() int {
	if p == nil {
		return 0
	}
	return p.classifier.PatternBytes()
}

// analyzePlaceless is Analyze and the path rules of p for a command whose home and
// working folder nobody knows.
func (p *Policy) analyzePlaceless(command string) (a shellclass.Analysis, hits, outside []string) {
	if p == nil {
		return p.Analyze(command, "", ""), nil, nil
	}
	return p.classifier.AnalyzePlaceless(command, p.paths)
}

// PathRules are the snapshot path rules, by ID.
func (p *Policy) PathRules() []shellclass.PathRule {
	if p == nil {
		return nil
	}
	return p.pathRules
}

// pathSet is the compiled path rules of p, with "~" globs resolved from home
// when it is set.
func (p *Policy) pathSet(home string) shellclass.PathSet {
	switch {
	case p == nil:
		return shellclass.PathSet{}
	case home == "":
		return p.paths
	}
	return shellclass.CompilePaths(shellclass.ExpandHome(p.pathRules, home))
}

// PathEval matches refs against the path rules of p with "~" resolved from
// home: hits are the deny and approval rules hit, outside the only rules
// not covering a ref. unresolved (an op the gateway cannot place) puts every
// only rule outside. No snapshot: no rules.
// ponytail: compiles the path rules on every call when home is set (each
// checked SFTP op); cache the compiled set per home if profiles show it.
func (p *Policy) PathEval(refs []shellclass.PathRef, home string, unresolved bool) (hits, outside []string) {
	return p.pathSet(home).Eval(refs, unresolved)
}

// MaskOutput is whose exec output the gateway masks: "agents", "all" or
// "none"; an older server sends none, which means "agents".
func (p *Policy) MaskOutput() string {
	if p == nil || p.maskOutput == "" {
		return "agents"
	}
	return p.maskOutput
}
