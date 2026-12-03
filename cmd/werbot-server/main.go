// Command werbot-server runs the werbot server roles and migrations.
package main

import (
	"github.com/werbot/werbot/internal/app"
	"github.com/werbot/werbot/pkg/werbot"
)

func main() { werbot.Main("werbot-server", app.Run) }
