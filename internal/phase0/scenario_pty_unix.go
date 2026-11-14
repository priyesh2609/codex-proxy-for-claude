//go:build darwin || linux

package phase0

import (
	"codex-proxy-for-claude/internal/clientkeys"
	"context"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

func runPTYProcess(parent context.Context, o processOptions, key *clientkeys.IssuedSecret) (out *ownedOutput, err error) {
	if key != nil {
		defer key.Destroy()
	}
	if o.Timeout <= 0 || o.Timeout > 30*time.Minute || o.Drive == nil {
		return nil, ErrProbeRejected
	}
	ctx, cancel := context.WithTimeout(parent, o.Timeout)
	defer cancel()
	master, slave, err := openProbePTY()
	if err != nil {
		return nil, ErrProbeRejected
	}
	defer master.Close()
	defer slave.Close()
	cmd := exec.CommandContext(ctx, o.Path, o.Args...)
	cmd.Env = o.Env
	cmd.Dir = o.Dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	cmd.Cancel = func() error { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); return cmd.Process.Kill() }
	if o.Supervisor != nil {
		if key == nil {
			return nil, ErrProbeRejected
		}
		cmd.Args = []string{"phase0-session-guardian"}
		cmd.Cancel = func() error { return o.Supervisor.call("abort", cmd.Process.Pid) }
	}
	cmd.WaitDelay = time.Second
	var read, write *os.File
	if key != nil {
		read, write, err = os.Pipe()
		if err != nil {
			return nil, ErrProbeRejected
		}
		defer read.Close()
		defer write.Close()
		cmd.ExtraFiles = []*os.File{read}
	}
	var controlRead, controlWrite, eventRead, eventWrite *os.File
	if o.Supervisor != nil {
		controlRead, controlWrite, err = os.Pipe()
		if err != nil {
			return nil, ErrProbeRejected
		}
		defer controlRead.Close()
		defer controlWrite.Close()
		eventRead, eventWrite, err = os.Pipe()
		if err != nil {
			return nil, ErrProbeRejected
		}
		defer eventRead.Close()
		defer eventWrite.Close()
		cmd.ExtraFiles = append(cmd.ExtraFiles, controlRead, eventWrite)
	}
	out = &ownedOutput{limit: 4 << 20}
	defer func() {
		if recover() != nil {
			err = ErrProbeRejected
		}
		if err != nil {
			out.Destroy()
			out = nil
		}
	}()
	if err = cmd.Start(); err != nil {
		return out, ErrProbeRejected
	}
	if controlRead != nil {
		controlRead.Close()
		eventWrite.Close()
	}
	slave.Close()
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait(); close(waited) }()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		chunk := make([]byte, 32<<10)
		defer clear(chunk)
		for {
			n, e := master.Read(chunk)
			if n > 0 {
				if _, werr := out.Write(chunk[:n]); werr != nil {
					cancel()
					return
				}
			}
			if e != nil {
				return
			}
		}
	}()
	registered, finished := false, false
	var guardianDone chan error
	defer func() {
		cancel()
		if o.Supervisor != nil {
			controlWrite.Close()
			if registered && !finished {
				_ = o.Supervisor.call("abort", cmd.Process.Pid)
			}
		} else {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Process.Kill()
		}
		master.Close()
		<-waited
		<-drained
		if guardianDone != nil {
			eventRead.Close()
			if e := <-guardianDone; e != nil {
				err = ErrProbeRejected
			}
		}
		if registered && o.Supervisor.call("done", cmd.Process.Pid) != nil {
			err = ErrProbeRejected
		}
	}()
	if o.Supervisor != nil {
		if o.Supervisor.call("register", cmd.Process.Pid) != nil {
			return out, ErrProbeRejected
		}
		registered = true
		if _, err = controlWrite.Write([]byte("start\n")); err != nil {
			return out, ErrProbeRejected
		}
		guardianDone = make(chan error, 1)
		go func() {
			var message [8]byte
			_, e := io.ReadFull(eventRead, message[:])
			if e == nil && string(message[:]) == "closing\n" {
				e = o.Supervisor.call("close", cmd.Process.Pid)
				if e == nil {
					_, e = controlWrite.Write([]byte("closed\n"))
				}
			} else {
				e = ErrProbeRejected
			}
			if e != nil {
				controlWrite.Close()
				cancel()
			}
			guardianDone <- e
		}()
	}
	if key != nil {
		read.Close()
		_, e := write.Write(key.Bytes)
		ce := write.Close()
		key.Destroy()
		if e != nil || ce != nil {
			return out, ErrProbeRejected
		}
	}
	if err = o.Drive(ctx, master, out); err != nil {
		return out, ErrProbeRejected
	}
	select {
	case err = <-waited:
		if err != nil {
			return out, ErrProbeRejected
		}
		finished = true
	case <-ctx.Done():
		return out, ErrProbeRejected
	}
	if ctx.Err() != nil {
		return out, ErrProbeRejected
	}
	return out, nil
}

func openProbePTY() (*os.File, *os.File, error) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, ErrProbeRejected
	}
	master := os.NewFile(uintptr(fd), "phase0-pty")
	ok := false
	defer func() {
		if !ok {
			master.Close()
		}
	}()
	var name string
	switch runtime.GOOS {
	case "darwin":
		var path [128]byte
		_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), 0x40807453, uintptr(unsafe.Pointer(&path[0])))
		if e != 0 {
			return nil, nil, ErrProbeRejected
		}
		for _, request := range []uintptr{0x20007454, 0x20007452} {
			_, _, e = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), request, 0)
			if e != 0 {
				return nil, nil, ErrProbeRejected
			}
		}
		for i, c := range path {
			if c == 0 {
				name = string(path[:i])
				break
			}
		}
	case "linux":
		if unix.IoctlSetPointerInt(fd, 0x40045431, 0) != nil {
			return nil, nil, ErrProbeRejected
		}
		n, err := unix.IoctlGetInt(fd, 0x80045430)
		if err != nil {
			return nil, nil, ErrProbeRejected
		}
		name = "/dev/pts/" + strconv.Itoa(n)
	default:
		return nil, nil, ErrProbeRejected
	}
	slaveFD, err := unix.Open(name, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, ErrProbeRejected
	}
	ok = true
	return master, os.NewFile(uintptr(slaveFD), "phase0-pty-slave"), nil
}
