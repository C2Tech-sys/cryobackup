package updater

import (
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"strings"
	"unicode"
)

// The second of the two independent checks (ADR 0041 decision 2): the MSI's
// Authenticode signature, and its signer's name.
var (
	// ErrAuthenticodeInvalid: the file has no valid Authenticode signature
	// (unsigned, tampered, untrusted root, revoked, expired untimestamped).
	ErrAuthenticodeInvalid = errors.New("updater: the MSI's Authenticode signature does not verify")
	// ErrPublisherMismatch: it verifies, but the signer is not buildinfo.Publisher.
	ErrPublisherMismatch = errors.New("updater: the MSI is signed by another publisher")
	// ErrAuthenticodeIncomplete: the check could not complete (revocation
	// servers unreachable, for one). It fails closed and is tried again later.
	ErrAuthenticodeIncomplete = errors.New("updater: the MSI's Authenticode check could not complete")
)

// Authenticode checks a file's signature and its publisher. Production is
// WinVerifyTrust (authenticode_windows.go); tests fake it.
type Authenticode interface {
	Verify(path, publisher string) error
}

// AuthenticodeFunc adapts a function to Authenticode.
type AuthenticodeFunc func(path, publisher string) error

// Verify calls f.
func (f AuthenticodeFunc) Verify(path, publisher string) error { return f(path, publisher) }

var (
	oidCommonName   = asn1.ObjectIdentifier{2, 5, 4, 3}
	oidOrganization = asn1.ObjectIdentifier{2, 5, 4, 10}
)

// publisherMatches applies the RMM wrapper's rule
// (deploy/windows/rmm/install-cryobackup.ps1, Test-CryoSignature): one of the
// signer certificate's subject CN or O values equals the publisher exactly,
// ignoring case ordinally (no culture rules), after trimming the publisher.
func publisherMatches(cert *x509.Certificate, publisher string) bool {
	want := strings.TrimSpace(publisher)
	if want == "" || cert == nil {
		return false
	}
	for _, v := range subjectValues(cert.Subject) {
		if equalFoldOrdinal(v, want) {
			return true
		}
	}
	return false
}

// subjectValues lists every CN and O value of a subject, in order.
func subjectValues(n pkix.Name) []string {
	var out []string
	for _, atv := range n.Names {
		if !atv.Type.Equal(oidCommonName) && !atv.Type.Equal(oidOrganization) {
			continue
		}
		if s, ok := atv.Value.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// equalFoldOrdinal is .NET's OrdinalIgnoreCase: equal when each pair of
// characters is equal after simple upper-casing. Go's strings.EqualFold also
// matches through case folding orbits (the Kelvin sign and K), which an
// ordinal comparison does not; this compares rune by rune with
// unicode.ToUpper only, so U+00DF never equals "SS".
func equalFoldOrdinal(a, b string) bool {
	ra, rb := []rune(a), []rune(b)
	if len(ra) != len(rb) {
		return false
	}
	for i := range ra {
		if ra[i] != rb[i] && upper(ra[i]) != upper(rb[i]) {
			return false
		}
	}
	return true
}

func upper(r rune) rune { return unicode.ToUpper(r) }
