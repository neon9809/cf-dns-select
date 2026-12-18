package web

import (
	"fmt"
	"path/filepath"
	"sort"
	"time"

	"github.com/neon9809/cf-dns-select/config"
	"github.com/neon9809/cf-dns-select/speedtest"
)

// runSpeedTests 按配置的 IP 版本执行测速并返回排名后的结果：
//   - 仅 IPv4：只测 IPv4 段；
//   - 双栈：先测 IPv4，再追加一轮 IPv6（IPv6 轮失败只记录日志，不影响 IPv4 结果），合并后统一排名；
//   - 仅 IPv6：只测 IPv6 段；没有可用结果时直接报错（通常是本机网络没有 IPv6）。
func runSpeedTests(cfg *config.Config, onProgress speedtest.ProgressFunc) ([]speedtest.Result, error) {
	report := func(p speedtest.Progress) {
		if onProgress != nil {
			onProgress(p)
		}
	}
	v4 := speedtest.Options{
		IPFile:          cfg.IPFile,
		Port:            cfg.Port,
		Httping:         cfg.Httping,
		CFColo:          cfg.CFColo,
		MaxDelayMs:      cfg.MaxDelay,
		MinSpeedMBps:    cfg.MinSpeed,
		TestCount:       cfg.TestCount,
		PingTimes:       cfg.PingTimes,
		Routines:        cfg.Routines,
		TestAll:         cfg.TestAll,
		DisableDownload: cfg.DisableDownload,
		URL:             cfg.TestURL,
	}
	// ipv6.txt 跟随 IP 段文件所在目录，非 Docker 部署时不再依赖 CWD
	v6File := "ipv6.txt"
	if dir := filepath.Dir(cfg.IPFile); dir != "." && dir != "" {
		v6File = filepath.Join(dir, "ipv6.txt")
	}
	v6 := v4
	v6.IPFile = v6File
	v6.TestAll = false // IPv6 段太大，固定随机采样

	if cfg.IPv6Only() {
		report(speedtest.Progress{Phase: "ping", PhaseLabel: "IPv6 测速中", Current: 0, Total: 0})
		results, err := speedtest.Run(v6, onProgress)
		if err != nil {
			return nil, fmt.Errorf("IPv6 测速没有可用结果，请确认本机网络已启用 IPv6（%v）", err)
		}
		return results, nil
	}

	results, err := speedtest.Run(v4, onProgress)
	if err != nil {
		return nil, err
	}
	if !cfg.TestsIPv6() {
		return results, nil
	}
	report(speedtest.Progress{Phase: "ping", PhaseLabel: "IPv6 测速中", Current: 0, Total: 0})
	v6Results, err6 := speedtest.Run(v6, onProgress)
	if err6 != nil {
		fmt.Printf("[%s] IPv6 测速跳过: %v\n", time.Now().Format("2006-01-02 15:04:05"), err6)
		return results, nil
	}
	all := append(append([]speedtest.Result(nil), results...), v6Results...)
	sort.SliceStable(all, func(i, j int) bool {
		// 启用下载测速时按速度排名（与 IPv4 轮一致），速度相同再比丢包/延迟
		if !cfg.DisableDownload && all[i].SpeedMBps != all[j].SpeedMBps {
			return all[i].SpeedMBps > all[j].SpeedMBps
		}
		if all[i].LossRate != all[j].LossRate {
			return all[i].LossRate < all[j].LossRate
		}
		return all[i].DelayMs < all[j].DelayMs
	})
	return all, nil
}
