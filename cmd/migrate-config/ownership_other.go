//go:build !unix

package main

import "os"

// Unix UID/GID ownership does not apply on these platforms.
func preserveOwnership(_ *os.File, _ os.FileInfo) error { return nil }
