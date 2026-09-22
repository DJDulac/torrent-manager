// A separate module on purpose: esbuild is a development tool, and the
// application's dependency list stays small and auditable without it.
module github.com/sblah/torrent-manager/tools/jscheck

go 1.23

require github.com/evanw/esbuild v0.28.2

require golang.org/x/sys v0.0.0-20220715151400-c0bba94af5f8 // indirect
