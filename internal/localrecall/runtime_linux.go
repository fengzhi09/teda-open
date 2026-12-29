//go:build linux

package localrecall

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

func configureChildProc(cmd *exec.Cmd, detached bool) {
	attr := &syscall.SysProcAttr{Setpgid: true}
	if !detached {
		// 宿主进程异常退出时由内核自动回收本地 llama-server，避免孤儿进程与内存滞留。
		attr.Pdeathsig = syscall.SIGTERM
	}
	cmd.SysProcAttr = attr
}

func signalProcessGroup(pid int, sig syscall.Signal) error {
	if pid <= 0 {
		return nil
	}
	return syscall.Kill(-pid, sig)
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err != nil && err != syscall.EPERM {
		return false
	}
	if state, _, _, err := readProcStat(pid); err == nil && (state == "Z" || state == "X") {
		return false
	}
	return true
}

// verifyPIDListensOnLoopbackPort 核验 127.0.0.1:<port> 的 LISTEN 套接字确实由指定进程持有，防止端口劫持。
func verifyPIDListensOnLoopbackPort(pid, port int) (bool, error) {
	target := fmt.Sprintf("0100007F:%04X", port)
	raw, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		return false, err
	}
	var inodes []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 10 && strings.EqualFold(fields[1], target) && fields[3] == "0A" {
			inodes = append(inodes, "socket:["+fields[9]+"]")
		}
	}
	if len(inodes) == 0 {
		return false, nil
	}
	fdDir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if link, err := os.Readlink(filepath.Join(fdDir, entry.Name())); err == nil && slices.Contains(inodes, link) {
			return true, nil
		}
	}
	return false, nil
}

// readProcStat 读取 /proc/<pid>/stat 的状态、进程组 ID 与启动时钟刻。
func readProcStat(pid int) (string, int, string, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", 0, "", err
	}
	s := string(raw)
	rparen := strings.LastIndexByte(s, ')')
	if rparen < 0 || rparen+2 >= len(s) {
		return "", 0, "", fmt.Errorf("无法解析 /proc/%d/stat", pid)
	}
	fields := strings.Fields(s[rparen+2:])
	// comm 右括号后：索引 0 为 state，索引 2 为 pgrp，索引 19 为 starttime。
	if len(fields) <= 19 {
		return "", 0, "", fmt.Errorf("/proc/%d/stat 字段不足", pid)
	}
	pgrp, err := strconv.Atoi(fields[2])
	if err != nil {
		return "", 0, "", err
	}
	if _, err := strconv.ParseUint(fields[19], 10, 64); err != nil {
		return "", 0, "", err
	}
	return fields[0], pgrp, fields[19], nil
}

// readProcIdentity 读取 /proc/<pid>/stat 的进程组 ID 与启动时钟刻，用于精确核验自有进程组并防止 PID 复用误杀。
func readProcIdentity(pid int) (int, string, error) {
	state, pgrp, ticks, err := readProcStat(pid)
	if err != nil {
		return 0, "", err
	}
	if state == "Z" || state == "X" {
		return 0, "", fmt.Errorf("进程 %d 已处于终止态 %s", pid, state)
	}
	return pgrp, ticks, nil
}

// readProcStartTicks 读取 /proc/<pid>/stat 的启动时钟刻，用于防止 PID 复用误杀无关进程。
func readProcStartTicks(pid int) (string, error) {
	_, ticks, err := readProcIdentity(pid)
	return ticks, err
}

// readProcExe 读取内核记录的进程真实可执行文件路径（ELF 指向二进制，脚本指向解释器）。
func readProcExe(pid int) (string, error) {
	return os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
}

func readProcCmdline(pid int) ([]string, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return nil, err
	}
	parts := strings.Split(string(raw), "\x00")
	for len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts, nil
}

// verifyProcCommand 要求进程命令行头部（进入 -m 参数前）存在与 expected 完全相等的参数项，不做子串匹配。
func verifyProcCommand(pid int, expected string) bool {
	if expected == "" {
		return false
	}
	args, err := readProcCmdline(pid)
	if err != nil {
		return false
	}
	return cmdlineHeadMatches(args, expected)
}

// fileIdentity 返回文件经符号链接解析后的设备号、inode、长度与修改时间，用于发现同名文件被替换或修改。
func fileIdentity(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d:%d", st.Dev, st.Ino, info.Size(), info.ModTime().UnixNano())
}
