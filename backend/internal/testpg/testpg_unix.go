//go:build !windows

package testpg

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
)

// processAlive reports whether pid names a running process (EPERM still
// means it exists, just not ours to signal).
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// watchdogScript waits for the test process ($1) to exit, then stops the
// instance it started ($2 = pg_ctl, $3 = data dir) and deletes the directory.
// It covers deaths that skip Main's deferred cleanup (a panicking test, the
// -timeout panic, SIGKILL). On a normal exit Main stops the instance and kills
// the watchdog first.
const watchdogScript = `while kill -0 "$1" 2>/dev/null; do sleep 1; done
"$2" stop -D "$3" -m immediate -w >/dev/null 2>&1
rm -rf "$3"`

// watchdogPipeScript 是 root 下的看门狗:它降权运行,不能向 root 的测试进程发信号(kill -0 会被拒,看起来
// 就像测试进程已经退出),所以改为读一根管道 —— 测试进程握着写端,它一退出(不管怎么退出)管道就关上,
// cat 读到结束,接着停实例、删目录。
const watchdogPipeScript = `cat >/dev/null
"$1" stop -D "$2" -m immediate -w >/dev/null 2>&1
rm -rf "$2"`

// watchdogPipes 握着看门狗管道的写端,直到测试进程退出:*os.File 被回收时会关掉描述符,看门狗就会提前动手。
var watchdogPipes []*os.File

func startWatchdog(pgCtl, dir string) *exec.Cmd {
	if cred := pgCredential(); cred != nil {
		r, w, err := os.Pipe()
		if err != nil {
			return nil
		}
		cmd := exec.Command("/bin/sh", "-c", watchdogPipeScript, "testpg-watchdog", pgCtl, dir)
		cmd.Stdin = r
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: cred}
		if err := cmd.Start(); err != nil {
			r.Close()
			w.Close()
			return nil
		}
		r.Close()
		watchdogPipes = append(watchdogPipes, w)
		return cmd
	}
	cmd := exec.Command("/bin/sh", "-c", watchdogScript, "testpg-watchdog", strconv.Itoa(os.Getpid()), pgCtl, dir)
	// Own process group: a terminal Ctrl-C must not kill it before it cleans up.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil
	}
	return cmd
}

// ---------------------------------------------------------------- root 下降权

// initdb 与 pg_ctl 拒绝以 root 运行(容器里常见)。root 下起临时实例时,这三个程序改由一个非特权用户
// (postgres,没有就 nobody)运行,实例目录交给它(prepareInstanceDir)。不是 root 时什么都不做。

var (
	pgCredOnce sync.Once
	pgCred     *syscall.Credential
)

// pgCredential:root 下 PostgreSQL 子进程降权用的身份;不是 root 时为 nil。
func pgCredential() *syscall.Credential {
	pgCredOnce.Do(func() {
		if os.Geteuid() != 0 {
			return
		}
		for _, name := range []string{"postgres", "nobody"} {
			u, err := user.Lookup(name)
			if err != nil {
				continue
			}
			uid, err1 := strconv.ParseUint(u.Uid, 10, 32)
			gid, err2 := strconv.ParseUint(u.Gid, 10, 32)
			if err1 != nil || err2 != nil || uid == 0 {
				continue
			}
			pgCred = &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), NoSetGroups: true}
			return
		}
	})
	return pgCred
}

// dropPrivileges:root 下让 PostgreSQL 的子进程以非特权用户运行。
func dropPrivileges(cmd *exec.Cmd) {
	cred := pgCredential()
	if cred == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Credential = cred
}

// prepareInstanceDir:root 下把实例目录交给降权的用户,并让它进得去上级目录。上级目录只补"可进入"位
// (o+x),不给读写 —— t.TempDir() 一类 0700 的目录,降权的用户原本走不到里面。
func prepareInstanceDir(dir string) error {
	cred := pgCredential()
	if cred == nil {
		return nil
	}
	if err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, int(cred.Uid), int(cred.Gid))
	}); err != nil {
		return err
	}
	for p := filepath.Dir(dir); ; p = filepath.Dir(p) {
		fi, err := os.Stat(p)
		if err != nil {
			return err
		}
		if fi.Mode().Perm()&0o001 == 0 {
			if err := os.Chmod(p, fi.Mode().Perm()|0o001); err != nil {
				return err
			}
		}
		if next := filepath.Dir(p); next == p {
			return nil
		}
	}
}
