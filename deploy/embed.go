// Package deploy embeds the deployment files the server hands out.
package deploy

import _ "embed" // the go:embed directives below

// InstallScript is install.sh as it is in the repository. The server fills in
// its URL, its version and PackageKey (internal/app, GET /install.sh).
//
//go:embed install.sh
var InstallScript string

// PackageKey is the public key of the package repository, ASCII armor. It is
// empty until the owner creates the key (docs/maintainers/pkg-repo.md).
//
//go:embed pkg/werbot.asc
var PackageKey string
