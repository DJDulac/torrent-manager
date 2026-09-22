package config

import _ "embed"

//go:embed example.yaml
var example string

// Example returns the commented starter configuration written by
// `tm config init`.
func Example() string { return example }
