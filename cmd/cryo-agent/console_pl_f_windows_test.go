//go:build windows

package main

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// plfInterruptHelper turns the test binary into a stand-in for the service:
// "swallow" installs swallowConsoleInterrupts, "default" does not. It prints
// "ready", waits two seconds and exits 0 if it is still alive.
const plfInterruptHelper = "CRYO_PLF_INTERRUPT_HELPER"

func TestPLFInterruptHelper(t *testing.T) {
	mode := os.Getenv(plfInterruptHelper)
	if mode == "" {
		t.Skip("helper process only")
	}
	if mode == "swallow" {
		swallowConsoleInterrupts()
	}
	os.Stdout.WriteString("ready\n")
	time.Sleep(2 * time.Second)
}

// plfBreak starts the helper in its own process group on this console, sends
// CTRL_BREAK_EVENT to that group, and returns how the helper ended.
func plfBreak(t *testing.T, mode string) error {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestPLFInterruptHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(), plfInterruptHelper+"="+mode)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(out)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("helper ended before it was ready: %v", err)
		}
		if strings.TrimSpace(line) == "ready" {
			break
		}
	}
	if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(cmd.Process.Pid)); err != nil {
		_ = cmd.Process.Kill()
		t.Skipf("no console to send CTRL_BREAK on: %v", err)
	}
	go func() { _, _ = r.WriteTo(nopWriter{}) }()
	return cmd.Wait()
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

// PL-F F3: the service now owns a console; a CTRL_BREAK for its process group
// must not end it.
func TestServiceSurvivesConsoleInterrupts(t *testing.T) {
	if err := plfBreak(t, "swallow"); err != nil {
		t.Fatalf("a process with swallowConsoleInterrupts ended on CTRL_BREAK: %v", err)
	}
	// Control: without it Go's default handling ends the process, so the
	// helper really received the event.
	var ee *exec.ExitError
	if err := plfBreak(t, "default"); !errors.As(err, &ee) {
		t.Fatalf("control: the helper without the handler survived CTRL_BREAK (%v): the event never arrived", err)
	}
}
