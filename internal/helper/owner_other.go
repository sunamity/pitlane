//go:build !unix

package helper

import "io/fs"

func ownerOf(fs.FileInfo) int { return -1 }
