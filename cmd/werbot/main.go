// Command werbot is the werbot client.
package main

import (
	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/pkg/werbot"
)

func main() { werbot.Main("werbot", cli.Run) }
