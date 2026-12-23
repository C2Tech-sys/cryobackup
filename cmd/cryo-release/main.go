// Command cryo-release is the operator's release-signing tool (ADR 0041
// decision 2). It makes and keeps the Ed25519 release key, signs the release
// manifest of an agent MSI on the build PC, and checks a signed release. The
// private key never leaves the key file, which is encrypted under a
// passphrase; the console and the agents only ever see the public key.
//
// Subcommands:
//
//	keygen   make a new release key file           --out FILE
//	pubkey   print a key file's public key string  --key FILE
//	sign     write and sign the manifest of an MSI --key FILE --msi PATH --version X.Y.Z
//	         --restic-version V --restic-sha256 HEX [--min-windows-build N] [--released-at T]
//	         [--notes S] [--out-dir D]
//	verify   check a signed manifest (and an MSI)  --pub KEY|FILE --manifest FILE --sig FILE [--msi PATH]
//	keys     check public key strings              --pub KEY[,KEY...]
//	version  print the build stamp
//
// The passphrase is read from the console without echo. --passphrase-file
// reads it from a file instead, for throwaway test keys in CI only: a real
// release key's passphrase never belongs in a file.
//
// Exit codes: 0 ok, 1 usage, 2 verification or input failure, 3 internal error.
// Nothing prints the private key or the passphrase.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/c2tech-sys/cryobackup/internal/buildinfo"
)

// Exit codes.
const (
	exitOK       = 0
	exitUsage    = 1
	exitFailure  = 2 // verification or input failure
	exitInternal = 3
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		usage(stderr)
		return exitUsage
	}
	switch args[0] {
	case "keygen":
		return cmdKeygen(args[1:], stdout, stderr)
	case "pubkey":
		return cmdPubkey(args[1:], stdout, stderr)
	case "sign":
		return cmdSign(args[1:], stdout, stderr)
	case "verify":
		return cmdVerify(args[1:], stdout, stderr)
	case "keys":
		return cmdKeys(args[1:], stdout, stderr)
	case "version":
		fmt.Fprintln(stdout, buildinfo.String("cryo-release"))
		return exitOK
	case "help", "-h", "--help":
		usage(stdout)
		return exitOK
	}
	usage(stderr)
	return exitUsage
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage: cryo-release <command> [flags]

commands:
  keygen   make a new release key file, encrypted under a passphrase (asked twice, at least
           12 characters); prints the public key string to put into the agent build and the
           console configuration. Never overwrites a file; the directory must exist and be
           writable, which is checked before the passphrase is asked for.
             --out FILE  [--passphrase-file FILE]
  pubkey   print the public key string of a key file (no passphrase needed)
             --key FILE
  sign     compute the MSI's size and SHA-256, write <name>.manifest.json and
           <name>.manifest.sig next to it (or in --out-dir), and verify them with the key's
           own public key before reporting success. Never overwrites a file.
             --key FILE  --msi PATH  --version X.Y.Z  --restic-version V  --restic-sha256 HEX
             [--min-windows-build N (default 10240)]  [--released-at RFC3339 (default now, UTC)]
             [--notes TEXT]  [--out-dir DIR]  [--passphrase-file FILE]
  verify   check a manifest's signature and contents; with --msi also the MSI's name, size
           and SHA-256. --pub is a public key string, a comma-separated list of them, a file
           holding one, or a key file.
             --pub KEY|FILE  --manifest FILE  --sig FILE  [--msi PATH]
  keys     check public key strings (comma-separated, as CRYO_RELEASE_PUBLIC_KEYS and the
           console's release_public_keys hold them) and print each in canonical form
             --pub KEY[,KEY...]
  version  print the build stamp

  --passphrase-file FILE  for throwaway test keys in CI only: read the passphrase from FILE
                          (one trailing line end removed) instead of asking on the console.
                          A real release key's passphrase is typed, never stored.

exit codes: 0 ok, 1 usage, 2 verification or input failure, 3 internal error
`)
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("cryo-release "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// parse parses the flags and refuses stray arguments. ok is false on a usage
// error, which has been reported.
func parse(fs *flag.FlagSet, args []string, stderr io.Writer) bool {
	if err := fs.Parse(args); err != nil {
		return false
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "%s: unexpected argument %q\n", fs.Name(), fs.Arg(0))
		return false
	}
	return true
}

// required reports the first empty required flag as a usage error.
func required(fs *flag.FlagSet, stderr io.Writer, flags map[string]string, order ...string) bool {
	for _, name := range order {
		if flags[name] == "" {
			fmt.Fprintf(stderr, "%s: --%s is required\n", fs.Name(), name)
			return false
		}
	}
	return true
}

// failure is an error with its exit code.
type failure struct {
	code int
	err  error
}

func (f *failure) Error() string { return f.err.Error() }
func (f *failure) Unwrap() error { return f.err }

// inputErr and internalErr tag an error with exit 2 or exit 3.
func inputErr(err error) error    { return &failure{code: exitFailure, err: err} }
func internalErr(err error) error { return &failure{code: exitInternal, err: err} }

// report prints err and returns its exit code (exit 2 unless tagged).
func report(stderr io.Writer, name string, err error) int {
	fmt.Fprintln(stderr, "cryo-release "+name+": "+err.Error())
	var f *failure
	if errors.As(err, &f) {
		return f.code
	}
	return exitFailure
}
