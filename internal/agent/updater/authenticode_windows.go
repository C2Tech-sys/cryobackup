//go:build windows

package updater

import (
	"crypto/x509"
	"errors"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// WinTrust is the production Authenticode check: WinVerifyTrust with the
// generic Authenticode policy (WINTRUST_ACTION_GENERIC_VERIFY_V2), no UI,
// revocation checked for the whole chain except the root, then the signer
// certificate of the chain WinVerifyTrust built, matched against the
// publisher. It never installs or trusts anything itself.
type WinTrust struct {
	// noRevocation turns revocation checking off (tests: no network).
	noRevocation bool
}

var (
	modWintrust                     = windows.NewLazySystemDLL("wintrust.dll")
	procWTHelperProvDataFromState   = modWintrust.NewProc("WTHelperProvDataFromStateData")
	procWTHelperGetProvSignerFromCh = modWintrust.NewProc("WTHelperGetProvSignerFromChain")
	procWTHelperGetProvCertFromCh   = modWintrust.NewProc("WTHelperGetProvCertFromChain")
)

// cryptProviderCert is the head of CRYPT_PROVIDER_CERT (wintrust.h): the
// size, then the certificate context.
type cryptProviderCert struct {
	Size uint32
	Cert *windows.CertContext
}

// Verify checks path's signature and its publisher.
func (w WinTrust) Verify(path, publisher string) error {
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return ErrAuthenticodeInvalid
	}
	file := &windows.WinTrustFileInfo{Size: uint32(unsafe.Sizeof(windows.WinTrustFileInfo{})), FilePath: p16}
	data := &windows.WinTrustData{
		Size:                            uint32(unsafe.Sizeof(windows.WinTrustData{})),
		UIChoice:                        windows.WTD_UI_NONE,
		RevocationChecks:                windows.WTD_REVOKE_WHOLECHAIN,
		UnionChoice:                     windows.WTD_CHOICE_FILE,
		StateAction:                     windows.WTD_STATEACTION_VERIFY,
		FileOrCatalogOrBlobOrSgnrOrCert: unsafe.Pointer(file),
		ProvFlags:                       windows.WTD_REVOCATION_CHECK_CHAIN_EXCLUDE_ROOT,
	}
	if w.noRevocation {
		data.RevocationChecks = windows.WTD_REVOKE_NONE
		data.ProvFlags = 0
	}
	verr := windows.WinVerifyTrustEx(windows.InvalidHWND, &windows.WINTRUST_ACTION_GENERIC_VERIFY_V2, data)
	defer func() {
		data.StateAction = windows.WTD_STATEACTION_CLOSE
		_ = windows.WinVerifyTrustEx(windows.InvalidHWND, &windows.WINTRUST_ACTION_GENERIC_VERIFY_V2, data)
	}()
	if verr != nil {
		return trustError(verr)
	}
	cert, err := signerCert(data.StateData)
	if err != nil {
		// A signature WinVerifyTrust accepted but whose signer cannot be read
		// is not accepted: fail closed.
		return ErrAuthenticodeIncomplete
	}
	if !publisherMatches(cert, publisher) {
		return ErrPublisherMismatch
	}
	return nil
}

// trustError maps WinVerifyTrust's answer: the revocation check that could
// not complete is ErrAuthenticodeIncomplete (tried again later), anything
// else ErrAuthenticodeInvalid.
func trustError(err error) error {
	var e syscall.Errno
	if errors.As(err, &e) {
		switch windows.Handle(e) {
		case windows.CERT_E_REVOCATION_FAILURE, windows.CRYPT_E_REVOCATION_OFFLINE, windows.CRYPT_E_NO_REVOCATION_CHECK:
			return ErrAuthenticodeIncomplete
		}
	}
	return ErrAuthenticodeInvalid
}

// signerCert returns the leaf certificate of the first signer's chain from
// the state WinVerifyTrust kept (WTD_STATEACTION_VERIFY).
func signerCert(state windows.Handle) (*x509.Certificate, error) {
	if err := modWintrust.Load(); err != nil {
		return nil, err
	}
	prov, _, _ := procWTHelperProvDataFromState.Call(uintptr(state))
	if prov == 0 {
		return nil, errors.New("no provider data")
	}
	sgnr, _, _ := procWTHelperGetProvSignerFromCh.Call(prov, 0, 0, 0)
	if sgnr == 0 {
		return nil, errors.New("no signer")
	}
	pc, _, _ := procWTHelperGetProvCertFromCh.Call(sgnr, 0)
	if pc == 0 {
		return nil, errors.New("no signer certificate")
	}
	// pc points into memory wintrust.dll owns until the state is closed; it
	// is converted through its address so vet's uintptr rule is not tripped
	// by a pointer that never was a Go pointer.
	c := (*cryptProviderCert)(*(*unsafe.Pointer)(unsafe.Pointer(&pc)))
	if c.Cert == nil || c.Cert.EncodedCert == nil || c.Cert.Length == 0 {
		return nil, errors.New("no signer certificate")
	}
	der := unsafe.Slice(c.Cert.EncodedCert, c.Cert.Length)
	return x509.ParseCertificate(append([]byte(nil), der...))
}
