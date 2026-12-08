// The e2e rig's own helpers (e2e/README.md): a module of its own, so that nothing here is part
// of hsctl's module or binary.
module github.com/Rishikesh01/homeserver/e2e/tools

go 1.26.0

require github.com/miekg/dns v1.1.74

require (
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
)
