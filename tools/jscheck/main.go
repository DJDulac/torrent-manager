// Command jscheck parses the frontend's module graph and resolves every
// import, using esbuild's Go API.
//
// It exists because the frontend has no build step and no JavaScript
// toolchain: a syntax error or an import naming something a module does
// not export would otherwise be invisible until the browser silently
// stopped rendering. It is not a build step — the committed files are
// still exactly what ships — and it is a separate module so esbuild never
// becomes a dependency of the application.
package main

import (
	"fmt"
	"os"

	"github.com/evanw/esbuild/pkg/api"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: jscheck <entrypoint.js> [...]")
		os.Exit(2)
	}

	result := api.Build(api.BuildOptions{
		EntryPoints: os.Args[1:],
		Bundle:      true, // follow imports so unresolved ones are errors
		Write:       false,
		Format:      api.FormatESModule,
		Target:      api.ES2022,
		Platform:    api.PlatformBrowser,
		LogLevel:    api.LogLevelSilent,
	})

	for _, w := range result.Warnings {
		fmt.Printf("WARN  %s\n", location(w.Location, w.Text))
	}
	for _, e := range result.Errors {
		fmt.Printf("ERROR %s\n", location(e.Location, e.Text))
	}
	if len(result.Errors) > 0 {
		os.Exit(1)
	}
	fmt.Printf("parsed and resolved %d entrypoint(s) cleanly, %d warning(s)\n",
		len(os.Args)-1, len(result.Warnings))
}

func location(loc *api.Location, text string) string {
	if loc == nil {
		return text
	}
	return fmt.Sprintf("%s:%d:%d %s", loc.File, loc.Line, loc.Column, text)
}
