package web

import "embed"

//go:embed index.html manifest.webmanifest sw.js icon-180.png icon-192.png icon-512.png
var FS embed.FS
