//go:build unix

package main

import (
	"fmt"
	"os"
	"syscall"
)

func preserveOwnership(file *os.File, original os.FileInfo) error {
	want, ok := original.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("无法读取原配置文件的属主、属组")
	}
	current, err := file.Stat()
	if err != nil {
		return err
	}
	owner := current.Sys().(*syscall.Stat_t)
	if owner.Uid == want.Uid && owner.Gid == want.Gid {
		return nil
	}
	if err := file.Chown(int(want.Uid), int(want.Gid)); err != nil {
		return err
	}
	current, err = file.Stat()
	if err != nil {
		return err
	}
	owner = current.Sys().(*syscall.Stat_t)
	if owner.Uid != want.Uid || owner.Gid != want.Gid {
		return fmt.Errorf("文件系统未能保留原配置文件的属主、属组")
	}
	return nil
}
