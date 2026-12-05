// Command swap is the detached self-update helper, run inside a
// short-lived container built from the just-pulled :latest image:
//
//	cdt-server swap <old-container-id> <new-container-id> <name>
//
// It stops the old container, removes it, renames the new container
// to the old name and starts it, persisting the outcome to
// <DataDir>/last_update.json so the new panel process can show it in
// the update popup.
//
// It must run detached from the panel process: the swap stops the
// panel's own container, which would kill any updater running inside
// it (the v3.1.5 stall — new container Created but never started,
// old container stopped, panel 502).
package main

import (
	"fmt"
	"log"
	"os"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/update"
)

// runSwapMain implements `cdt-server swap`. Exit 0 on success,
// non-zero on failure.
func runSwapMain(args []string) int {
	if len(args) != 3 {
		fmt.Fprintf(os.Stderr, "用法：cdt-server swap <旧容器 ID> <新容器 ID> <容器名>\n")
		return 2
	}
	oldID, newID, name := args[0], args[1], args[2]
	cfg := config.Load()
	if err := os.MkdirAll(cfg.DataDir, 0755); err != nil {
		fmt.Fprintf(os.Stderr, "创建数据目录失败：%v\n", err)
		return 1
	}
	inProgress := &update.RunResult{OK: false, Message: "更新进行中", At: time.Now().Unix()}
	_ = update.WriteLastRunFile(cfg.DataDir, inProgress)
	err := update.RunSwap(oldID, newID, name)
	var result *update.RunResult
	if err != nil {
		result = &update.RunResult{OK: false, Message: err.Error(), At: time.Now().Unix()}
	} else {
		result = &update.RunResult{OK: true, Message: "已更新并重启", At: time.Now().Unix()}
	}
	_ = update.WriteLastRunFile(cfg.DataDir, result)
	if err != nil {
		log.Printf("在线更新换容器失败：%v", err)
		return 1
	}
	log.Printf("在线更新完成：%s 已重建并启动", name)
	return 0
}
