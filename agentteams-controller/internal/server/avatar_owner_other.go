//go:build !unix

package server

import "os"

// Platforms without POSIX ownership use the directory's native permissions.
func inheritAvatarOwner(*os.File, string) error { return nil }
