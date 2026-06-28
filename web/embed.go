package web

import "embed"

// Assets contains the static htmx frontend.
//
//go:embed index.html assets
var Assets embed.FS
