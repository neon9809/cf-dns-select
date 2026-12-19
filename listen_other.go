//go:build !unix

package main

import "net"

// listenUnix 在非 Unix 系统上直接创建监听 socket（没有文件权限的概念）。
func listenUnix(path string) (net.Listener, error) {
	return net.Listen("unix", path)
}
