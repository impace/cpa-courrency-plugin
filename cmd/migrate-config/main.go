// Run only after stopping CPA: go run ./cmd/migrate-config -config /path/config.yaml
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"cpa-account-concurrency-impace/internal/configmigration"
)

func main() {
	path := flag.String("config", "", "CPA 实际配置文件的路径（先停止 CPA）")
	check := flag.Bool("check", false, "只检查，不写入文件")
	flag.Parse()
	if err := run(*path, *check); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(path string, check bool) error {
	if path == "" {
		return fmt.Errorf("必须用 -config 指定文件，并先停止 CPA")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("仅处理普通配置文件，不跟随符号链接")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	out, changed, err := configmigration.Migrate(raw)
	if err != nil {
		return err
	}
	if !changed {
		fmt.Println("无需迁移：未找到旧 ID，原文件未改动。")
		return nil
	}
	if check {
		fmt.Println("可迁移：将保留账号配置并更换插件 ID；未写入文件。")
		return nil
	}
	backup := path + ".before-concurrency-impace-" + time.Now().Format("20060102-150405.000000000") + ".bak"
	file, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(raw)
	metadataErr := preserveFileMetadata(file, info)
	syncErr, closeErr := file.Sync(), file.Close()
	if writeErr != nil {
		return writeErr
	}
	if metadataErr != nil {
		return fmt.Errorf("保留备份文件属性失败，原文件未替换：%w", metadataErr)
	}
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}
	// 完整备份后，在同目录写临时文件并替换，避免中途写入失败截断配置。
	temp, err := os.CreateTemp(filepath.Dir(path), ".concurrency-migration-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	if _, err := temp.Write(out); err != nil {
		return err
	}
	if err := preserveFileMetadata(temp, info); err != nil {
		return fmt.Errorf("保留配置文件属性失败，原文件未替换：%w", err)
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	latest, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, latest) {
		return fmt.Errorf("配置在迁移期间被修改，已停止；请确认 CPA 已停止后重试")
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return fmt.Errorf("替换失败，原文件及备份 %s 均保留：%w", backup, err)
	}
	fmt.Printf("已迁移插件 ID，备份：%s\n只限制 account_limits 中列出的账号，旧 max_concurrency 不再生效。\n请替换旧动态库并使用新页面路由，避免同时加载新旧插件。\n", backup)
	return nil
}

func preserveFileMetadata(file *os.File, original os.FileInfo) error {
	// Changing ownership can clear permission bits, so apply permissions last.
	if err := preserveOwnership(file, original); err != nil {
		return err
	}
	const permissionBits = os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	want := original.Mode() & permissionBits
	if err := file.Chmod(want); err != nil {
		return err
	}
	current, err := file.Stat()
	if err != nil {
		return err
	}
	if current.Mode()&permissionBits != want {
		return fmt.Errorf("文件系统未能保留原配置文件的权限位")
	}
	return nil
}
