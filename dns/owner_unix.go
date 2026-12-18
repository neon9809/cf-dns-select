//go:build unix

package dns

import (
	"os"
	"syscall"
)

// keepOwner 让替换后的新文件沿用原文件的属主：rename 出来的新文件属于当前进程的用户，
// 容器以 root 运行而规则文件原属别的用户时会被改掉。无权修改时忽略（如非 root 运行）。
func keepOwner(path string, orig os.FileInfo) {
	st, ok := orig.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	_ = os.Chown(path, int(st.Uid), int(st.Gid))
}
