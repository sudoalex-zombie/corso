// Package product holds the product's name in one place so it can be
// renamed by changing these constants (and the installer's NAME variable).
package product

const (
	// Name is the display name.
	Name = "LibreArca"
	// Slug is used for the binary, system user, service and directories.
	Slug = "librearca"
)

// Version is stamped at build time with -ldflags "-X ...product.Version=v0.1.0".
var Version = "dev"
