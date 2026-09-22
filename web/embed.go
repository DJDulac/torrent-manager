// Package web embeds the frontend. The assets are served byte-for-byte as
// committed: no bundler, no transpiler, no build step. A contributor with
// only a Go toolchain can change the UI, and a release stays one file.
package web

import (
	"embed"
	"io/fs"
)

//go:embed index.html login.html css js assets
var files embed.FS

// FS returns the embedded asset tree.
func FS() fs.FS { return files }
