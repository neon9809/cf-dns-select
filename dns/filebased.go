package dns

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/neon9809/cf-dns-select/config"
)

// ErrUnknownProvider 未知实例类型。
var ErrUnknownProvider = errors.New("未知的 DNS 实例类型")

// 文件型 provider 的规则文件格式。
const (
	fileFormatHosts       = "hosts"        // dnsmasq hostsdir / addn-hosts 格式
	fileFormatSmartDNS    = "smartdns"     // smartdns conf-file 格式（address /domain/ip）
	fileFormatMosDNSHosts = "mosdns_hosts" // mosdns hosts 插件外部文件格式（domain ip）
)

// managedFileMark 受管文件的归属标识：文件以此开头即视为由本工具生成与接管。
const managedFileMark = "# 由 cf-dns-select 自动生成与接管"

// managedFileHeader 受管文件头注释：标识本文件由本工具生成，请勿手工编辑。
const managedFileHeader = managedFileMark + "，请勿手工编辑\n# 最后更新: %s\n"

// backupSuffix 接管非本工具生成的文件时，首次覆盖前保存的备份后缀。
const backupSuffix = ".cf-dns-select.bak"

// fileClient 文件型 DNS（dnsmasq / SmartDNS / MosDNS）的 Provider 实现。
//
// 调研结论：这三者均无运行时记录 CRUD API，管理方式为「受管规则文件 +
// reload/重启（dnsmasq hostsdir 可自动热读入）」。因此：
//   - ListRewrites：解析受管文件内容（只报告本工具管理的条目）；
//   - ReplaceRewrites：整文件重写 + 执行可选的 ReloadCmd；
//   - TestConnection：校验受管文件所在目录可写。
//
// 覆盖保护：目标文件已有内容但不是本工具生成时，仅在用户确认接管（Adopted）后才覆盖，
// 并在首次覆盖前保留一份备份——用户若把规则文件指到 SmartDNS / dnsmasq 的主配置，
// 不会因此丢掉现有配置。
type fileClient struct {
	format    string // fileFormat* 常量
	name      string // provider 标识
	rulesFile string // 受管规则文件绝对路径
	reloadCmd string // 写入后执行的加载命令（可选）
	adopted   bool   // 用户已确认接管已存在的目标文件
}

// NewFileBased 创建文件型 provider。
func NewFileBased(inst config.AdguardInstance, name, format string) Provider {
	return &fileClient{
		format:    format,
		name:      name,
		rulesFile: inst.RulesFile,
		reloadCmd: inst.ReloadCmd,
		adopted:   inst.Adopted,
	}
}

func (c *fileClient) Name() string { return c.name }

func (c *fileClient) TestConnection() error {
	if c.rulesFile == "" {
		return fmt.Errorf("未配置受管规则文件路径（rules_file）")
	}
	dir := c.rulesFile[:strings.LastIndex(c.rulesFile, "/")]
	if dir == "" {
		dir = "."
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("规则目录不可访问 %q: %w", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%q 不是目录", dir)
	}
	f, err := os.OpenFile(c.rulesFile, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("规则文件不可写 %q: %w", c.rulesFile, err)
	}
	return f.Close()
}

// fileState 报告受管文件的存在性与归属。foreign 表示文件已有内容但不是本工具生成的。
func (c *fileClient) fileState() (exists, foreign bool, err error) {
	data, err := os.ReadFile(c.rulesFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false, nil
		}
		return false, false, err
	}
	return true, len(data) > 0 && !strings.HasPrefix(string(data), managedFileMark), nil
}

func (c *fileClient) ListRewrites() ([]RewriteEntry, error) {
	data, err := os.ReadFile(c.rulesFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []RewriteEntry{}, nil
		}
		return nil, err
	}
	out := make([]RewriteEntry, 0)
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		switch c.format {
		case fileFormatHosts:
			// "1.2.3.4 domain"（系统 hosts 顺序）
			if len(fields) >= 2 {
				out = append(out, RewriteEntry{Domain: fields[1], Answer: fields[0], Enabled: true})
			}
		case fileFormatSmartDNS:
			// "address /domain/ip"（address 与规则体之间有空格）；多个 IP 为逗号分隔
			if len(fields) >= 2 && fields[0] == "address" && strings.HasPrefix(fields[1], "/") {
				body := strings.TrimSuffix(strings.TrimPrefix(fields[1], "/"), "/")
				if i := strings.LastIndex(body, "/"); i > 0 {
					for _, a := range strings.Split(body[i+1:], ",") {
						// "-" / "#" / "-4" 等特殊取值不是 IP，不属于可比对的地址记录
						if a = strings.TrimSpace(a); a != "" && a != "#" && !strings.HasPrefix(a, "-") {
							out = append(out, RewriteEntry{Domain: body[:i], Answer: a, Enabled: true})
						}
					}
				}
			}
		case fileFormatMosDNSHosts:
			// "domain ip"（mosdns hosts：域名在前 IP 在后）
			if len(fields) >= 2 {
				out = append(out, RewriteEntry{Domain: fields[0], Answer: fields[1], Enabled: true})
			}
		}
	}
	return out, nil
}

// NeedsAdoption 目标文件已有内容且不是本工具生成时需要用户确认；entries 为其中可解析的规则条目。
func (c *fileClient) NeedsAdoption() (bool, []RewriteEntry, error) {
	_, foreign, err := c.fileState()
	if err != nil || !foreign {
		return false, nil, err
	}
	list, err := c.ListRewrites()
	return true, list, err
}

// render 按目标产品格式渲染期望集合。
// SmartDNS 同一域名的多个 IP 输出为一条逗号分隔的规则（address /domain/ip1,ip2），
// 其余格式每个 IP 一行。
func (c *fileClient) render(want map[string]map[string]bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, managedFileHeader, time.Now().Format("2006-01-02 15:04:05"))
	for _, d := range sortedDomains(want) {
		answers := sortedAnswers(want[d])
		switch c.format {
		case fileFormatHosts:
			for _, a := range answers {
				fmt.Fprintf(&b, "%s %s\n", a, d)
			}
		case fileFormatSmartDNS:
			if len(answers) > 0 {
				fmt.Fprintf(&b, "address /%s/%s\n", d, strings.Join(answers, ","))
			}
		case fileFormatMosDNSHosts:
			for _, a := range answers {
				fmt.Fprintf(&b, "%s %s\n", d, a)
			}
		}
	}
	return b.String()
}

// sortedDomains / sortedAnswers 给 map 一个确定的输出顺序（域名升序；IP 按字符串序）。
func sortedDomains(want map[string]map[string]bool) []string {
	domains := make([]string, 0, len(want))
	for d := range want {
		domains = append(domains, d)
	}
	sort.Strings(domains)
	return domains
}

func sortedAnswers(set map[string]bool) []string {
	answers := make([]string, 0, len(set))
	for a := range set {
		answers = append(answers, a)
	}
	sort.Strings(answers)
	return answers
}

func (c *fileClient) ReplaceRewrites(want map[string]map[string]bool) (SyncStats, error) {
	var stats SyncStats

	_, foreign, err := c.fileState()
	if err != nil {
		return stats, err
	}
	if foreign && !c.adopted {
		return stats, fmt.Errorf("%s 已有内容且不是由本工具生成，已拒绝覆盖；请为它指定独立的规则文件，或重新添加实例时确认接管", c.rulesFile)
	}

	old, err := c.ListRewrites()
	if err != nil {
		return stats, err
	}
	newCount := 0
	for _, answers := range want {
		newCount += len(answers)
	}

	// 原文件的权限位与属主：替换、备份后的新文件都沿用，避免把用户原来的 0640 / 其他用户属主改掉
	var orig os.FileInfo
	if fi, statErr := os.Stat(c.rulesFile); statErr == nil {
		orig = fi
	}
	perm := os.FileMode(0o644)
	if orig != nil {
		perm = orig.Mode().Perm()
	}

	// 首次接管外部文件：覆盖前保留一份原始备份（之后文件带本工具的头，不再重复备份）
	if foreign {
		backup := c.rulesFile + backupSuffix
		if _, statErr := os.Stat(backup); statErr != nil {
			data, readErr := os.ReadFile(c.rulesFile)
			if readErr != nil {
				return stats, fmt.Errorf("读取原文件失败，未覆盖: %w", readErr)
			}
			if writeErr := writeFileAtomic(backup, data, perm, orig); writeErr != nil {
				return stats, fmt.Errorf("备份原文件失败，未覆盖: %w", writeErr)
			}
		}
	}

	content := c.render(want)
	if err := writeFileAtomic(c.rulesFile, []byte(content), perm, orig); err != nil {
		return stats, fmt.Errorf("写入受管规则文件失败 %q: %w", c.rulesFile, err)
	}
	stats.Written = newCount
	stats.Removed = len(old)

	// 执行可选的加载命令（如重启 smartdns/mosdns；dnsmasq hostsdir 无需此步）
	if cmd := strings.TrimSpace(c.reloadCmd); cmd != "" {
		if out, err := exec.Command("/bin/sh", "-c", cmd).CombinedOutput(); err != nil {
			return stats, fmt.Errorf("加载命令执行失败 (%s): %v: %s", cmd, err, strings.TrimSpace(string(out)))
		}
	}
	return stats, nil
}

// writeFileAtomic 用 data 替换 path 的内容：优先「同目录临时文件 + rename」，
// 读的一方（如 dnsmasq 的 hostsdir）不会读到写了一半的内容，写入中途失败也不会留下被截断的文件。
//
// 建不出临时文件（所在目录不可写，用户只给了文件写权限）或 rename 覆盖不了 path
// （path 是单个文件 bind mount 的挂载点，rename 报 EBUSY）时，退回到原地截断重写（旧行为）。
// 临时文件本身写失败（如磁盘满）不回退，避免反而把原有内容截断掉。
//
// owner 非空时，rename 出来的新文件沿用它的属主（原地写入不改变属主，无需处理）。
func writeFileAtomic(path string, data []byte, perm os.FileMode, owner os.FileInfo) error {
	err := writeViaTempFile(resolveWritePath(path), data, perm, owner)
	if err == nil {
		return nil
	}
	if !errors.Is(err, errTempFileUnavailable) {
		return err
	}
	return writeInPlace(path, data, perm)
}

// errTempFileUnavailable 表示临时文件方案在此环境走不通（目录不可写 / 挂载点无法 rename）。
var errTempFileUnavailable = errors.New("临时文件方案不可用")

// renameFile 单独成变量，便于测试中模拟「挂载点无法 rename」。
var renameFile = os.Rename

func writeViaTempFile(path string, data []byte, perm os.FileMode, owner os.FileInfo) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cf-dns-select-*")
	if err != nil {
		return fmt.Errorf("%w: %v", errTempFileUnavailable, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // rename 成功后临时文件已不存在，此处无事发生
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := renameFile(tmpName, path); err != nil {
		return fmt.Errorf("%w: %v", errTempFileUnavailable, err)
	}
	if owner != nil {
		keepOwner(path, owner)
	}
	return nil
}

// writeInPlace 打开已有文件（或新建）后截断重写。
func writeInPlace(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// resolveWritePath 把路径上的符号链接解析成真实路径：rename 替换的是链接本身而不是它指向的文件，
// 规则文件是软链接时必须写到链接的目标上（与原地写入的行为一致）。解析不了时原样返回。
func resolveWritePath(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return path
	}
	return filepath.Join(dir, filepath.Base(path))
}
