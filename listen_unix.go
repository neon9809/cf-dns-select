//go:build unix

package main

import (
	"net"
	"syscall"
)

// listenUnix 创建监听 socket，并让 socket 文件一出生就是 0666：内核按「0777 去掉进程的文件模式掩码」
// 决定新建 socket 文件的权限，所以创建期间把掩码设为 0111（去掉执行位、保留读写位）。
// 这样不依赖事后 chmod——个别文件系统（例如虚拟机共享给容器的目录）不允许修改 socket 文件的权限。
// 放开到 0666 是因为连接它的是以别的用户身份运行的本机反向代理 / 网关进程；能连上 socket 的
// 只有本机进程，接口本身仍需登录。
func listenUnix(path string) (net.Listener, error) {
	old := syscall.Umask(0o111)
	defer syscall.Umask(old)
	return net.Listen("unix", path)
}
