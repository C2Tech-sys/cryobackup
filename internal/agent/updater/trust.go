package updater

import (
	"strings"

	"github.com/c2tech-sys/cryobackup/internal/release"
)

// Trust is what this build trusts for self-update, set at build time
// (internal/buildinfo): its own version, the release public keys and the
// Authenticode publisher (ADR 0041 decisions 2 and 8).
type Trust struct {
	Version   string
	Keys      []release.PublicKey
	Publisher string
}

// Mode says whether self-update is on and, when it is off, how loudly to say
// so. Level is "" (on), "info" (off by design: a development build or a build
// without a release key) or "warning" (off because the build is misbuilt: a
// malformed key, or keys without a publisher; that must be visible).
type Mode struct {
	On      bool
	Level   string
	Message string
}

// Evaluate decides self-update on or off from the build stamp: on only when
// version is a release X.Y.Z, keys parses to at least one key and publisher is
// set. The messages are fixed phrases; they never repeat a key.
func Evaluate(version, keys, publisher string) (Trust, Mode) {
	t := Trust{Version: version, Publisher: strings.TrimSpace(publisher)}
	parsed, err := release.ParseTrustedKeys(keys)
	switch {
	case err != nil:
		return t, Mode{Level: "warning", Message: "self-update is off: this build is misbuilt (a release key built into it is malformed)"}
	case len(parsed) == 0:
		return t, Mode{Level: "info", Message: "self-update is off: this build carries no release key (it is upgraded by its RMM)"}
	case t.Publisher == "":
		return t, Mode{Level: "warning", Message: "self-update is off: this build is misbuilt (it carries release keys but no Authenticode publisher)"}
	case !release.IsRelease(version):
		return t, Mode{Level: "info", Message: "self-update is off: this build is not a release version"}
	}
	t.Keys = parsed
	return t, Mode{On: true}
}
