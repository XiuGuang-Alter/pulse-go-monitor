// Package web embeds the dashboard served by Pulse.
package web

import "embed"

// Assets contains only public dashboard files.
//
//go:embed index.html *.js *.css
var Assets embed.FS
