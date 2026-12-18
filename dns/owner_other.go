//go:build !unix

package dns

import "os"

// keepOwner 非 Unix 平台没有可沿用的 uid/gid，什么都不做。
func keepOwner(string, os.FileInfo) {}
