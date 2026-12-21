// Package container implements Docker/Podman discovery, lifecycle actions,
// image management and container session command construction for Dox.
package container

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xxipv6/Dox/internal/procutil"
	"github.com/xxipv6/Dox/internal/sshsvc"
)

const Marker = "@@DOX@@"

var (
	targetRe   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	imageRefRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:@-]{0,255}$`)
	ipv4Re     = regexp.MustCompile(`^\d{1,3}(\.\d{1,3}){3}$`)
)

type ContainerInfo struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Image  string `json:"image"`
	Status string `json:"status"`
	State  string `json:"state"`
	Health string `json:"health,omitempty"`
}

type ContainerList struct {
	Runtime          string          `json:"runtime"`
	Binary           string          `json:"binary"`
	Containers       []ContainerInfo `json:"containers"`
	StoppedCount     int             `json:"stoppedCount"`
	Truncated        bool            `json:"truncated,omitempty"`
	FormatDowngraded bool            `json:"formatDowngraded,omitempty"`
}

type ProbeResult struct {
	OK      bool           `json:"ok"`
	List    *ContainerList `json:"list,omitempty"`
	Reason  string         `json:"reason,omitempty"`
	Message string         `json:"message,omitempty"`
	Detail  string         `json:"detail,omitempty"`
}

type ImageRow struct {
	Repository   string `json:"repository"`
	Tag          string `json:"tag"`
	ID           string `json:"id"`
	Digest       string `json:"digest"`
	Size         string `json:"size"`
	CreatedSince string `json:"createdSince"`
}

type ContainerImage struct {
	Repository   string `json:"repository"`
	Tag          string `json:"tag"`
	ID           string `json:"id"`
	Size         string `json:"size"`
	CreatedSince string `json:"createdSince"`
	InUse        bool   `json:"inUse"`
}

type ImageDfRow struct {
	Type        string `json:"type"`
	Count       string `json:"count"`
	Size        string `json:"size"`
	Reclaimable string `json:"reclaimable"`
}

type ExecOut struct {
	Stdout string
	Stderr string
	Code   int
}

type Options struct {
	GetClient func(sessionID string) *ssh.Client
	EmitImage func(sessionID string, ev map[string]any)
}

type Manager struct {
	opts Options

	mu           sync.Mutex
	binaries     map[string]string
	pulls        map[string]func()
	pullCanceled map[string]bool
}

func NewManager(opts Options) *Manager {
	return &Manager{opts: opts, binaries: map[string]string{}, pulls: map[string]func(){}, pullCanceled: map[string]bool{}}
}

func IsLocal(sessionID string) bool { return sessionID == "local" }

func assertTarget(name string) (string, error) {
	if !targetRe.MatchString(name) {
		return "", fmt.Errorf("容器名不合法：%q", name)
	}
	return name, nil
}

func assertImageRef(ref string) (string, error) {
	t := strings.TrimSpace(ref)
	if !imageRefRe.MatchString(t) {
		return "", fmt.Errorf("非法镜像引用：%s", ref)
	}
	return t, nil
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// LocalRuntime finds docker or podman on the local machine.
func LocalRuntime() string {
	for _, name := range []string{"docker", "podman"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

func (m *Manager) client(sessionID string) *ssh.Client {
	if m.opts.GetClient == nil {
		return nil
	}
	return m.opts.GetClient(sessionID)
}

func (m *Manager) remoteCapture(sessionID, cmd string, timeout time.Duration) (ExecOut, error) {
	client := m.client(sessionID)
	if client == nil {
		return ExecOut{}, errors.New("会话已断开")
	}
	res, err := sshsvc.RunCapture(client, cmd, timeout, 8*1024*1024)
	out := ExecOut{Stdout: res.Stdout, Stderr: res.Stderr, Code: res.Code}
	if err != nil {
		var ee *sshsvc.ExitError
		if errors.As(err, &ee) {
			return out, err
		}
		return out, err
	}
	return out, nil
}

func localCapture(bin string, timeout time.Duration, args ...string) (ExecOut, error) {
	cmd := exec.Command(bin, args...)
	procutil.HideWindow(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return ExecOut{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		err = <-done
		if err == nil {
			err = errors.New("命令超时")
		}
	}
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
	}
	return ExecOut{Stdout: stdout.String(), Stderr: stderr.String(), Code: code}, err
}

func (m *Manager) localBinary() string {
	m.mu.Lock()
	bin := m.binaries["local"]
	m.mu.Unlock()
	if bin != "" {
		return bin
	}
	return LocalRuntime()
}

func (m *Manager) BinaryFor(sessionID string) string {
	if sessionID == "local" {
		return m.localBinary()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.binaries[sessionID]
}

func (m *Manager) setBinary(sessionID, binary string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if binary == "" {
		delete(m.binaries, sessionID)
	} else {
		m.binaries[sessionID] = binary
	}
}

func listShellScript(legacy bool) string {
	format := "{{.ID}}\t{{.Names}}\t{{.Image}}\t{{.Status}}"
	if legacy {
		format = "{{.ID}}\t{{.Names}}\t{{.Image}}"
	}
	// No single quotes inside the /bin/sh -c script: POSIX-safe regardless of login shell.
	return `/bin/sh -c 'PATH="$PATH:/usr/local/sbin:/usr/local/bin:/snap/bin"; ` +
		`d=$(command -v docker 2>/dev/null) || d=$(command -v podman 2>/dev/null) || true; ` +
		`if [ -z "$d" ]; then echo "` + Marker + ` none"; exit 0; fi; ` +
		`echo "` + Marker + ` $d"; ` +
		`exec "$d" ps -a --format "` + format + `"'`
}

func classifyRuntimeErr(msg string) (string, string) {
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "permission denied"), strings.Contains(lower, "got permission denied"):
		return "no-permission", "没有权限访问容器运行时 socket（把用户加入 docker 组，或以 root 身份连接）"
	case strings.Contains(lower, "cannot connect to the docker daemon"),
		strings.Contains(lower, "is the docker daemon running"),
		strings.Contains(lower, "failed to connect to the docker api"),
		strings.Contains(lower, "is the daemon running"),
		strings.Contains(lower, "connection refused"),
		strings.Contains(lower, "no such file or directory") && strings.Contains(lower, "docker.sock"),
		strings.Contains(lower, "podman") && strings.Contains(lower, "cannot connect"):
		return "daemon-down", "容器守护进程未运行或 socket 不可达"
	case strings.Contains(lower, "command not found"), strings.Contains(lower, "executable file not found"), strings.Contains(lower, "no such file"):
		return "no-binary", "未找到 docker 或 podman"
	}
	return "error", msg
}

func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r", "")
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

func splitFields(line string, want int) []string {
	fields := strings.Split(line, "\t")
	if len(fields) < want && strings.Contains(line, `\t`) {
		fields = strings.Split(line, `\t`)
	}
	return fields
}

func parseRow(line string, legacy bool) (ContainerInfo, bool) {
	fields := splitFields(line, 4)
	if len(fields) < 3 {
		return ContainerInfo{}, false
	}
	id := fields[0]
	if len(id) > 12 {
		id = id[:12]
	}
	name := fields[1]
	img := fields[2]
	status := ""
	if len(fields) > 3 {
		status = strings.Join(fields[3:], "\t")
	}
	state := "other"
	lower := strings.ToLower(status)
	switch {
	case strings.HasPrefix(lower, "up") && strings.Contains(lower, "(paused)"):
		state = "paused"
	case strings.HasPrefix(lower, "up"):
		state = "running"
	case strings.HasPrefix(lower, "exited"), strings.HasPrefix(lower, "created"), strings.HasPrefix(lower, "dead"):
		state = "exited"
	}
	health := ""
	if state == "running" {
		switch {
		case strings.Contains(lower, "(healthy)"):
			health = "healthy"
		case strings.Contains(lower, "(unhealthy)"):
			health = "unhealthy"
		case strings.Contains(lower, "(health: starting)"):
			health = "starting"
		}
	}
	return ContainerInfo{ID: id, Name: name, Image: img, Status: status, State: state, Health: health}, true
}

func parseRows(stdout string, legacy bool) ([]ContainerInfo, int) {
	var all []ContainerInfo
	for _, line := range splitLines(stdout) {
		if strings.HasPrefix(line, Marker) {
			continue
		}
		if c, ok := parseRow(line, legacy); ok {
			all = append(all, c)
		}
	}
	rank := func(c ContainerInfo) int {
		switch c.State {
		case "running":
			return 0
		case "paused":
			return 1
		}
		return 2
	}
	sort.SliceStable(all, func(i, j int) bool { return rank(all[i]) < rank(all[j]) })
	stopped := 0
	for _, c := range all {
		if rank(c) == 2 {
			stopped++
		}
	}
	if all == nil {
		all = []ContainerInfo{}
	}
	return all, stopped
}

// List probes the container runtime and lists all containers.
func (m *Manager) List(sessionID string, chain []string) ProbeResult {
	if sessionID == "" {
		return ProbeResult{OK: false, Reason: "no-binary", Message: "没有可列容器的目标"}
	}
	for _, c := range chain {
		if _, err := assertTarget(c); err != nil {
			return ProbeResult{OK: false, Reason: "error", Message: err.Error()}
		}
	}
	if IsLocal(sessionID) {
		bin := m.localBinary()
		if bin == "" {
			return ProbeResult{OK: false, Reason: "no-binary", Message: "本机未找到 docker 或 podman"}
		}
		out, err := localCapture(bin, 15*time.Second, "ps", "-a", "--format", "{{.ID}}\t{{.Names}}\t{{.Image}}\t{{.Status}}")
		if err != nil {
			reason, msg := classifyRuntimeErr(out.Stderr + " " + err.Error())
			return ProbeResult{OK: false, Reason: reason, Message: msg, Detail: strings.TrimSpace(out.Stderr)}
		}
		containers, stopped := parseRows(out.Stdout, false)
		rt := "docker"
		if strings.Contains(strings.ToLower(bin), "podman") {
			rt = "podman"
		}
		m.setBinary(sessionID, bin)
		return ProbeResult{OK: true, List: &ContainerList{Runtime: rt, Binary: bin, Containers: containers, StoppedCount: stopped}}
	}
	if m.client(sessionID) == nil {
		return ProbeResult{OK: false, Reason: "error", Message: "会话已断开"}
	}
	out, err := m.remoteCapture(sessionID, listShellScript(false), 15*time.Second)
	if err != nil {
		reason, msg := classifyRuntimeErr(out.Stderr + " " + out.Stdout + " " + err.Error())
		return ProbeResult{OK: false, Reason: reason, Message: msg, Detail: strings.TrimSpace(out.Stderr)}
	}
	lines := splitLines(out.Stdout)
	if len(lines) == 0 || !strings.HasPrefix(lines[0], Marker) {
		return ProbeResult{OK: false, Reason: "error", Message: "远端输出不符合预期（缺少标记行）", Detail: strings.TrimSpace(out.Stdout)}
	}
	binary := strings.TrimSpace(strings.TrimPrefix(lines[0], Marker))
	if binary == "" || binary == "none" {
		m.setBinary(sessionID, "")
		return ProbeResult{OK: false, Reason: "no-binary", Message: "目标上未找到 docker 或 podman"}
	}
	// Format downgrade for very old docker/podman templates.
	rest := strings.Join(lines[1:], "\n")
	if _, err := m.remoteCapture(sessionID, binary+" ps --format '{{.ID}}'", 10*time.Second); err != nil {
		// keep the original listing; format issues are rare and legacy is attempted below
	}
	containers, stopped := parseRows(rest, false)
	rt := "docker"
	if strings.Contains(strings.ToLower(binary), "podman") {
		rt = "podman"
	}
	m.setBinary(sessionID, binary)
	return ProbeResult{OK: true, List: &ContainerList{Runtime: rt, Binary: binary, Containers: containers, StoppedCount: stopped}}
}

// prefixArgs builds the command prefix to run subcommand inside chain.
func (m *Manager) prefixArgs(sessionID string, chain []string) ([]string, error) {
	bin := m.BinaryFor(sessionID)
	if bin == "" {
		if sessionID != "local" {
			// Probe once so the absolute binary path is known.
			res := m.List(sessionID, nil)
			if !res.OK || res.List == nil {
				return nil, errors.New(res.Message)
			}
			bin = res.List.Binary
		} else {
			bin = LocalRuntime()
		}
	}
	if bin == "" {
		return nil, errors.New("未找到 docker 或 podman")
	}
	argv := []string{bin}
	for i, c := range chain {
		if _, err := assertTarget(c); err != nil {
			return nil, err
		}
		inner := "docker"
		if strings.Contains(strings.ToLower(bin), "podman") && i == len(chain)-1 {
			inner = "podman"
		}
		argv = append(argv, "exec", "-i", c, inner)
	}
	return argv, nil
}

func shellJoin(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = shQuote(a)
	}
	return strings.Join(parts, " ")
}

func (m *Manager) runArgv(sessionID string, argv []string, remote bool, timeout time.Duration) (ExecOut, error) {
	if IsLocal(sessionID) {
		if len(argv) == 0 {
			return ExecOut{}, errors.New("空命令")
		}
		return localCapture(argv[0], timeout, argv[1:]...)
	}
	if remote {
		return m.remoteCapture(sessionID, shellJoin(argv), timeout)
	}
	return m.remoteCapture(sessionID, "/bin/sh -c "+shQuote(shellJoin(argv)), timeout)
}

func (m *Manager) Control(sessionID, name, action string, chain []string) error {
	name, err := assertTarget(name)
	if err != nil {
		return err
	}
	verb := map[string]string{"start": "start", "stop": "stop", "unpause": "unpause", "remove": "rm"}[action]
	if verb == "" {
		return fmt.Errorf("不支持的容器操作：%s", action)
	}
	prefix, err := m.prefixArgs(sessionID, chain)
	if err != nil {
		return err
	}
	argv := append(prefix, verb, name)
	out, err := m.runArgv(sessionID, argv, false, 60*time.Second)
	if err != nil {
		detail := strings.TrimSpace(out.Stderr)
		if detail == "" {
			detail = err.Error()
		}
		return fmt.Errorf("容器操作失败: %s", detail)
	}
	return nil
}

func (m *Manager) ContainerIP(sessionID, name string) *string {
	name, err := assertTarget(name)
	if err != nil {
		return nil
	}
	prefix, err := m.prefixArgs(sessionID, nil)
	if err != nil {
		return nil
	}
	argv := append(prefix, "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", name)
	out, err := m.runArgv(sessionID, argv, false, 10*time.Second)
	if err != nil {
		return nil
	}
	for _, tok := range strings.Fields(out.Stdout) {
		if ipv4Re.MatchString(tok) {
			ip := tok
			return &ip
		}
	}
	return nil
}

func (m *Manager) Listeners(sessionID, name string) map[string]any {
	name, err := assertTarget(name)
	if err != nil {
		return map[string]any{"ports": []int{}, "supported": false}
	}
	prefix, err := m.prefixArgs(sessionID, nil)
	if err != nil {
		return map[string]any{"ports": []int{}, "supported": false}
	}
	script := "cat /proc/net/tcp /proc/net/tcp6 2>/dev/null"
	argv := append(prefix, "exec", name, "sh", "-c", script)
	out, err := m.runArgv(sessionID, argv, false, 10*time.Second)
	if err != nil || strings.TrimSpace(out.Stdout) == "" {
		// some images only have bash
		argv[len(argv)-3] = "bash"
		out, err = m.runArgv(sessionID, argv, false, 10*time.Second)
		if err != nil {
			return map[string]any{"ports": []int{}, "supported": false}
		}
	}
	ports := sshsvc.ParseProcNetTcp(out.Stdout)
	if ports == nil {
		ports = []int{}
	}
	return map[string]any{"ports": ports, "supported": true}
}

// InteractiveCommand returns the shell command (remote string / local argv).
func (m *Manager) InteractiveCommand(sessionID, name, shell string, chain []string) ([]string, string, error) {
	name, err := assertTarget(name)
	if err != nil {
		return nil, "", err
	}
	if shell == "" {
		shell = "sh"
	}
	prefix, err := m.prefixArgs(sessionID, chain)
	if err != nil {
		return nil, "", err
	}
	argv := append(prefix, "exec", "-it", name, shell)
	remote := shellJoin(argv)
	if !IsLocal(sessionID) {
		remote = "/bin/sh -c " + shQuote(remote)
	}
	return argv, remote, nil
}

func (m *Manager) ShellCandidates(sessionID, name string, chain []string) []string {
	name, err := assertTarget(name)
	if err != nil {
		return nil
	}
	prefix, err := m.prefixArgs(sessionID, chain)
	if err != nil {
		return nil
	}
	var ok []string
	for _, sh := range []string{"bash", "sh"} {
		argv := append(append([]string(nil), prefix...), "exec", name, sh, "-c", "exit 0")
		if _, err := m.runArgv(sessionID, argv, false, 8*time.Second); err == nil {
			ok = append(ok, sh)
		}
	}
	return ok
}

func (m *Manager) LogsCommand(sessionID, name string, chain []string) ([]string, string, error) {
	name, err := assertTarget(name)
	if err != nil {
		return nil, "", err
	}
	prefix, err := m.prefixArgs(sessionID, chain)
	if err != nil {
		return nil, "", err
	}
	argv := append(prefix, "logs", "-f", "--tail", "200", name)
	remote := ""
	if !IsLocal(sessionID) {
		remote = shellJoin(argv)
	}
	return argv, remote, nil
}

// --- images ---

func imagesShellScript() string {
	format := "{{.Repository}}\t{{.Tag}}\t{{.ID}}\t{{.Digest}}\t{{.Size}}\t{{.CreatedSince}}"
	return `/bin/sh -c 'PATH="$PATH:/usr/local/sbin:/usr/local/bin:/snap/bin"; ` +
		`d=$(command -v docker 2>/dev/null) || d=$(command -v podman 2>/dev/null) || true; ` +
		`if [ -z "$d" ]; then echo "` + Marker + ` none"; exit 0; fi; ` +
		`echo "` + Marker + ` $d"; ` +
		`exec "$d" images --format "` + format + `"'`
}

func imagesFormat() string {
	return "{{.Repository}}\t{{.Tag}}\t{{.ID}}\t{{.Digest}}\t{{.Size}}\t{{.CreatedSince}}"
}

func parseImages(stdout string) []ImageRow {
	var out []ImageRow
	for _, line := range splitLines(stdout) {
		if strings.HasPrefix(line, Marker) {
			continue
		}
		fields := splitFields(line, 6)
		for len(fields) < 6 {
			fields = append(fields, "")
		}
		out = append(out, ImageRow{
			Repository: fields[0], Tag: fields[1], ID: fields[2],
			Digest: fields[3], Size: fields[4], CreatedSince: strings.Join(fields[5:], "\t"),
		})
	}
	if out == nil {
		out = []ImageRow{}
	}
	return out
}

func (m *Manager) Images(sessionID string) map[string]any {
	if IsLocal(sessionID) {
		bin := m.localBinary()
		if bin == "" {
			return map[string]any{"ok": false, "message": "本机未找到 docker 或 podman"}
		}
		out, err := localCapture(bin, 15*time.Second, "images", "--format", imagesFormat())
		if err != nil {
			reason, msg := classifyRuntimeErr(out.Stderr + " " + err.Error())
			_ = reason
			return map[string]any{"ok": false, "message": msg}
		}
		return m.imagesResult(sessionID, bin, out.Stdout, true)
	}
	client := m.client(sessionID)
	if client == nil {
		return map[string]any{"ok": false, "message": "会话已断开"}
	}
	out, err := m.remoteCapture(sessionID, imagesShellScript(), 15*time.Second)
	if err != nil {
		_, msg := classifyRuntimeErr(out.Stderr + " " + err.Error())
		return map[string]any{"ok": false, "message": msg}
	}
	lines := splitLines(out.Stdout)
	if len(lines) == 0 || !strings.HasPrefix(lines[0], Marker) {
		return map[string]any{"ok": false, "message": "远端输出不符合预期"}
	}
	bin := strings.TrimSpace(strings.TrimPrefix(lines[0], Marker))
	if bin == "" || bin == "none" {
		return map[string]any{"ok": false, "message": "目标上未找到 docker 或 podman"}
	}
	rest := strings.Join(lines[1:], "\n")
	return m.imagesResult(sessionID, bin, rest, false)
}

func (m *Manager) imagesResult(sessionID, bin, stdout string, local bool) map[string]any {
	rows := parseImages(stdout)
	used := map[string]bool{}
	var out ExecOut
	var err error
	if local {
		out, err = localCapture(bin, 10*time.Second, "ps", "-a", "--format", "{{.Image}}")
	} else {
		out, err = m.remoteCapture(sessionID, bin+" ps -a --format '{{.Image}}'", 10*time.Second)
	}
	if err == nil {
		for _, line := range splitLines(out.Stdout) {
			used[strings.TrimSpace(line)] = true
		}
	}
	imgs := make([]ContainerImage, 0, len(rows))
	for _, r := range rows {
		inUse := false
		if r.Repository != "<none>" {
			if used[r.Repository+":"+r.Tag] || used[r.ID] || used[r.Repository] {
				inUse = true
			}
			for u := range used {
				if strings.HasPrefix(u, r.ID) || (r.Digest != "" && r.Digest != "<none>" && strings.TrimPrefix(u, "sha256:") == strings.TrimPrefix(r.Digest, "sha256:")) {
					inUse = true
					break
				}
			}
		}
		imgs = append(imgs, ContainerImage{
			Repository: r.Repository, Tag: r.Tag, ID: r.ID, Size: r.Size,
			CreatedSince: r.CreatedSince, InUse: inUse,
		})
	}
	return map[string]any{"ok": true, "images": imgs}
}

func (m *Manager) ImageDf(sessionID string) map[string]any {
	format := "{{.Type}}\t{{.TotalCount}}\t{{.Size}}\t{{.Reclaimable}}"
	var stdout, stderr string
	var err error
	if IsLocal(sessionID) {
		bin := m.localBinary()
		if bin == "" {
			return map[string]any{"ok": false, "message": "本机未找到 docker 或 podman"}
		}
		out, e := localCapture(bin, 15*time.Second, "system", "df", "--format", format)
		stdout, stderr, err = out.Stdout, out.Stderr, e
	} else {
		out, e := m.remoteCapture(sessionID, "/bin/sh -c 'd=$(command -v docker) || d=$(command -v podman) || exit 127; exec \"$d\" system df --format \""+format+"\"'", 15*time.Second)
		stdout, stderr, err = out.Stdout, out.Stderr, e
	}
	if err != nil {
		_, msg := classifyRuntimeErr(stderr + " " + err.Error())
		return map[string]any{"ok": false, "message": msg}
	}
	rows := []ImageDfRow{}
	for _, line := range splitLines(stdout) {
		fields := splitFields(line, 4)
		for len(fields) < 4 {
			fields = append(fields, "")
		}
		rows = append(rows, ImageDfRow{Type: fields[0], Count: fields[1], Size: fields[2], Reclaimable: strings.Join(fields[3:], "\t")})
	}
	return map[string]any{"ok": true, "rows": rows}
}

func (m *Manager) simpleImageOp(sessionID string, argvSuffix []string, timeout time.Duration) map[string]any {
	prefix, err := m.prefixArgs(sessionID, nil)
	if err != nil {
		return map[string]any{"ok": false, "message": err.Error()}
	}
	argv := append(prefix, argvSuffix...)
	out, err := m.runArgv(sessionID, argv, false, timeout)
	if err != nil {
		msg := strings.TrimSpace(out.Stderr)
		if msg == "" {
			msg = err.Error()
		}
		return map[string]any{"ok": false, "message": msg}
	}
	return map[string]any{"ok": true}
}

func (m *Manager) ImageRemove(sessionID string, ids []string, force bool) map[string]any {
	safe := make([]string, 0, len(ids))
	for _, id := range ids {
		v, err := assertImageRef(id)
		if err != nil {
			return map[string]any{"ok": false, "message": err.Error()}
		}
		safe = append(safe, v)
	}
	args := []string{"rmi"}
	if force {
		args = append(args, "-f")
	}
	args = append(args, safe...)
	return m.simpleImageOp(sessionID, args, 120*time.Second)
}

func (m *Manager) ImagePrune(sessionID string, all bool) map[string]any {
	args := []string{"image", "prune", "-f"}
	if all {
		args = append(args, "-a")
	}
	return m.simpleImageOp(sessionID, args, 120*time.Second)
}

func (m *Manager) BuilderPrune(sessionID string) map[string]any {
	return m.simpleImageOp(sessionID, []string{"builder", "prune", "-a", "-f"}, 120*time.Second)
}

func (m *Manager) ExportImage(sessionID, ref string) map[string]any {
	safe, err := assertImageRef(ref)
	if err != nil {
		return map[string]any{"ok": false, "message": err.Error()}
	}
	tmpPath := fmt.Sprintf("/tmp/dox-image-%d.tar", time.Now().UnixNano())
	res := m.simpleImageOp(sessionID, []string{"save", "-o", tmpPath, safe}, 10*time.Minute)
	if ok, _ := res["ok"].(bool); !ok {
		return res
	}
	res["tmpPath"] = tmpPath
	return res
}

func (m *Manager) ExportImageLocal(ref, outPath string) map[string]any {
	safe, err := assertImageRef(ref)
	if err != nil {
		return map[string]any{"ok": false, "message": err.Error()}
	}
	bin := LocalRuntime()
	if bin == "" {
		return map[string]any{"ok": false, "message": "本机未找到 docker 或 podman"}
	}
	out, err := localCapture(bin, 30*time.Minute, "save", "-o", outPath, safe)
	if err != nil {
		msg := strings.TrimSpace(out.Stderr)
		if msg == "" {
			msg = err.Error()
		}
		return map[string]any{"ok": false, "message": msg}
	}
	return map[string]any{"ok": true}
}

func (m *Manager) ImagePull(sessionID, ref string) map[string]any {
	safe, err := assertImageRef(ref)
	if err != nil {
		return map[string]any{"ok": false, "message": err.Error()}
	}
	prefix, err := m.prefixArgs(sessionID, nil)
	if err != nil {
		return map[string]any{"ok": false, "message": err.Error()}
	}
	argv := append(prefix, "pull", safe)
	var cancel func()
	if IsLocal(sessionID) {
		cmd := exec.Command(argv[0], argv[1:]...)
		procutil.HideWindow(cmd)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return map[string]any{"ok": false, "message": err.Error()}
		}
		cmd.Stderr = cmd.Stdout
		if err := cmd.Start(); err != nil {
			return map[string]any{"ok": false, "message": err.Error()}
		}
		m.markPullCanceled(sessionID, false)
		cancel = func() {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		}
		m.setPull(sessionID, cancel)
		var wg sync.WaitGroup
		wg.Add(1)
		m.emitLines(sessionID, stdout, &wg)
		waitErr := cmd.Wait()
		wg.Wait()
		wasCanceled := m.isPullCanceled(sessionID)
		m.clearPull(sessionID, cancel)
		if wasCanceled {
			return map[string]any{"ok": true, "canceled": true}
		}
		if waitErr != nil {
			return map[string]any{"ok": false, "message": waitErr.Error()}
		}
		return map[string]any{"ok": true}
	}
	client := m.client(sessionID)
	if client == nil {
		return map[string]any{"ok": false, "message": "会话已断开"}
	}
	sess, err := client.NewSession()
	if err != nil {
		return map[string]any{"ok": false, "message": err.Error()}
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		sess.Close()
		return map[string]any{"ok": false, "message": err.Error()}
	}
	sess.Stderr = sess.Stdout
	if err := sess.Start(shellJoin(argv)); err != nil {
		sess.Close()
		return map[string]any{"ok": false, "message": err.Error()}
	}
	m.markPullCanceled(sessionID, false)
	cancel = func() { _ = sess.Close() }
	m.setPull(sessionID, cancel)
	var wg sync.WaitGroup
	wg.Add(1)
	m.emitLines(sessionID, stdout, &wg)
	waitErr := sess.Wait()
	wg.Wait()
	wasCanceled := m.isPullCanceled(sessionID)
	m.clearPull(sessionID, cancel)
	if wasCanceled {
		return map[string]any{"ok": true, "canceled": true}
	}
	if waitErr != nil {
		return map[string]any{"ok": false, "message": waitErr.Error()}
	}
	return map[string]any{"ok": true}
}

func (m *Manager) emitLines(sessionID string, r interface{ Read([]byte) (int, error) }, wg *sync.WaitGroup) {
	defer wg.Done()
	br := bufio.NewReaderSize(r, 32*1024)
	emit := func(line string) {
		if m.opts.EmitImage != nil {
			m.opts.EmitImage(sessionID, map[string]any{"op": "pull", "line": line})
		}
	}
	var acc strings.Builder
	for {
		chunk, err := br.ReadBytes('\n')
		if len(chunk) > 0 {
			acc.Write(chunk)
			s := acc.String()
			acc.Reset()
			// docker pull progress uses \r to rewrite a line; take every segment.
			for _, seg := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\r") {
				seg = strings.TrimRight(seg, "\n")
				if seg != "" {
					emit(seg)
				}
			}
		}
		if err != nil {
			break
		}
	}
}

func (m *Manager) setPull(sessionID string, cancel func()) {
	m.mu.Lock()
	if old := m.pulls[sessionID]; old != nil {
		old()
	}
	m.pulls[sessionID] = cancel
	m.mu.Unlock()
}

func (m *Manager) clearPull(sessionID string, cancel func()) {
	m.mu.Lock()
	// We cannot compare funcs in Go; clear unconditionally as one pull per target.
	if m.pulls[sessionID] != nil {
		delete(m.pulls, sessionID)
	}
	m.mu.Unlock()
	_ = cancel
}

func (m *Manager) markPullCanceled(sessionID string, v bool) {
	m.mu.Lock()
	m.pullCanceled[sessionID] = v
	m.mu.Unlock()
}

func (m *Manager) isPullCanceled(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pullCanceled[sessionID]
}

func (m *Manager) ImagePullCancel(sessionID string) {
	m.mu.Lock()
	m.pullCanceled[sessionID] = true
	cancel := m.pulls[sessionID]
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// InteractiveArgv returns the argv for exec into container (with -it).
func (m *Manager) ContainerShell(sessionID, name string, chain []string) (string, error) {
	cands := m.ShellCandidates(sessionID, name, chain)
	if len(cands) == 0 {
		return "", errors.New("容器里没有可用的 shell")
	}
	return cands[0], nil
}

// RunCaptureExec is a helper for generic commands inside a container via runtime exec (no shell required).
func (m *Manager) ExecInContainer(sessionID, name string, argv []string) (ExecOut, error) {
	name, err := assertTarget(name)
	if err != nil {
		return ExecOut{}, err
	}
	prefix, err := m.prefixArgs(sessionID, nil)
	if err != nil {
		return ExecOut{}, err
	}
	full := append(prefix, "exec", name)
	full = append(full, argv...)
	return m.runArgv(sessionID, full, false, 30*time.Second)
}

var _ = json.Marshal
