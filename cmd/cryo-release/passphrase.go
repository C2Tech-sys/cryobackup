package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"unicode/utf8"

	"github.com/c2tech-sys/cryobackup/internal/release"
)

// maxPassphrase caps a passphrase, typed or read from a file.
const maxPassphrase = 1024

// errNoConsole: standard input is not a console, so the passphrase cannot be
// asked for without echo.
var errNoConsole = errors.New("the passphrase is asked on the console, and standard input is not one (for a throwaway test key use --passphrase-file)")

// newPassphrase gets the passphrase of a new key: from passFile, or asked
// twice on the console. It must be at least release.MinPassphraseLen
// characters.
func newPassphrase(passFile string, stderr io.Writer) ([]byte, error) {
	var pass []byte
	if passFile != "" {
		p, err := readPassphraseFile(passFile)
		if err != nil {
			return nil, err
		}
		pass = p
	} else {
		first, err := promptHidden("Passphrase for the new release key: ", stderr)
		if err != nil {
			return nil, err
		}
		second, err := promptHidden("The same passphrase again: ", stderr)
		if err != nil {
			clear(first)
			return nil, err
		}
		same := bytes.Equal(first, second)
		clear(second)
		if !same {
			clear(first)
			return nil, inputErr(errors.New("the two passphrases differ"))
		}
		pass = first
	}
	if !utf8.Valid(pass) || utf8.RuneCount(pass) < release.MinPassphraseLen {
		clear(pass)
		return nil, inputErr(fmt.Errorf("the passphrase must be at least %d characters", release.MinPassphraseLen))
	}
	return pass, nil
}

// existingPassphrase gets the passphrase of an existing key file: from
// passFile, or asked once on the console.
func existingPassphrase(passFile string, stderr io.Writer) ([]byte, error) {
	if passFile != "" {
		return readPassphraseFile(passFile)
	}
	return promptHidden("Passphrase of the release key: ", stderr)
}

// readPassphraseFile reads a passphrase file (test keys only) and removes one
// trailing line end, so `echo` and an editor's final newline do not count.
func readPassphraseFile(path string) ([]byte, error) {
	data, err := readCapped(path, maxPassphrase+2)
	if err != nil {
		return nil, err
	}
	data = bytes.TrimSuffix(data, []byte("\n"))
	data = bytes.TrimSuffix(data, []byte("\r"))
	if len(data) == 0 || len(data) > maxPassphrase {
		clear(data)
		return nil, inputErr(errors.New("the passphrase file is empty or longer than 1024 bytes"))
	}
	return data, nil
}

// promptHidden writes prompt to stderr and reads one line from the console
// with echo off. Echo is restored afterwards, also when the user presses
// Ctrl+C, which ends the program with exit 2.
func promptHidden(prompt string, stderr io.Writer) ([]byte, error) {
	restore, err := echoOff(os.Stdin)
	if err != nil {
		return nil, inputErr(errNoConsole)
	}
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt)
	done := make(chan struct{})
	go func() {
		select {
		case <-interrupted:
			restore()
			fmt.Fprintln(stderr)
			os.Exit(exitFailure)
		case <-done:
		}
	}()
	defer func() {
		signal.Stop(interrupted)
		close(done)
		restore()
	}()
	fmt.Fprint(stderr, prompt)
	line, err := readLine(os.Stdin)
	fmt.Fprintln(stderr) // the Enter was not echoed
	if err != nil {
		return nil, inputErr(err)
	}
	return line, nil
}

// readLine reads up to a line feed, one byte at a time so nothing after the
// line is consumed, and drops a trailing carriage return.
func readLine(r io.Reader) ([]byte, error) {
	line := make([]byte, 0, maxPassphrase) // never regrown, so no copy of it is left behind
	b := make([]byte, 1)
	for {
		n, err := r.Read(b)
		if n == 1 {
			if b[0] == '\n' {
				break
			}
			if len(line) >= maxPassphrase {
				clear(line)
				return nil, errors.New("the passphrase is longer than 1024 bytes")
			}
			line = append(line, b[0])
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(line) == 0 {
				return nil, errors.New("no passphrase was entered")
			}
			break
		}
		if err != nil {
			clear(line)
			return nil, err
		}
	}
	return bytes.TrimSuffix(line, []byte("\r")), nil
}
