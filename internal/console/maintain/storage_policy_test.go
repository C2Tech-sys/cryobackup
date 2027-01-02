package maintain

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// The gateway credential must not be able to defeat bucket versioning (security
// review of 5f4a72c; Phase 0: "append-only + versioning/lifecycle, not
// immutability"). These tests parse the policy out of s3-init.sh, the template
// production policies copy, and check the versioning and documentation rules.

const (
	gatewayUser = "gw"
	adminUser   = "adm"
)

// scriptPolicy extracts the bucket policy s3-init.sh writes, expands its shell variables with
// sample values and returns the statements of each user.
func scriptPolicy(t *testing.T, script string) map[string][]map[string]any {
	t.Helper()
	m := regexp.MustCompile(`(?s)cat > "\$TMP/policy\.json" <<EOF\n(.*?)\nEOF\n`).FindStringSubmatch(script)
	if m == nil {
		t.Fatal("s3-init.sh has no heredoc for policy.json")
	}
	body := strings.NewReplacer(
		"$LISTPFX", `"pfx", "pfx/*"`,
		"$OBJECTS", "arn:aws:s3:::bkt/pfx/*",
		"$LOCKS", "arn:aws:s3:::bkt/pfx/*/locks/*",
		"$BUCKET", "bkt",
		"$LAB_GATEWAY_ACCESS_KEY", gatewayUser,
		"$LAB_ADMIN_ACCESS_KEY", adminUser,
	).Replace(m[1])
	if strings.Contains(body, "$") {
		t.Fatalf("unexpanded variable in the policy:\n%s", body)
	}
	var doc struct{ Statement []map[string]any }
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("the policy is not valid JSON after expansion: %v\n%s", err, body)
	}
	out := map[string][]map[string]any{}
	for i, st := range doc.Statement {
		who, _ := st["Principal"].(map[string]any)
		names := stringList(t, who["AWS"])
		if len(who) != 1 || len(names) != 1 || (names[0] != gatewayUser && names[0] != adminUser) {
			t.Fatalf("statement %d: principal %v, want exactly one of the two lab users", i, st["Principal"])
		}
		out[names[0]] = append(out[names[0]], st)
	}
	return out
}

func stringList(t *testing.T, v any) []string {
	t.Helper()
	if s, ok := v.(string); ok {
		return []string{s}
	}
	raw, ok := v.([]any)
	if !ok {
		t.Fatalf("not a string or list: %v", v)
	}
	out := make([]string, 0, len(raw))
	for _, e := range raw {
		s, ok := e.(string)
		if !ok {
			t.Fatalf("not a string: %v", e)
		}
		out = append(out, s)
	}
	return out
}

func TestGatewayPolicyHasNoVersionOrLifecycleRights(t *testing.T) {
	pol := scriptPolicy(t, readDeploy(t, "compose", "s3-init.sh"))
	allowed := map[string]bool{
		"s3:GetBucketLocation": true, "s3:ListBucket": true, "s3:GetObject": true,
		"s3:PutObject": true, "s3:DeleteObject": true,
	}
	forbidden := []string{"s3:DeleteObjectVersion", "s3:PutLifecycleConfiguration", "s3:PutBucketVersioning", "s3:BypassGovernanceRetention"}
	stmts := pol[gatewayUser]
	if len(stmts) == 0 {
		t.Fatal("gateway policy has no statements")
	}
	for i, st := range stmts {
		if st["Effect"] != "Allow" {
			t.Errorf("statement %d: effect %v (the template is allow-only)", i, st["Effect"])
		}
		if _, ok := st["NotAction"]; ok {
			t.Errorf("statement %d uses NotAction", i)
		}
		res := stringList(t, st["Resource"])
		for _, a := range stringList(t, st["Action"]) {
			if !allowed[a] {
				t.Errorf("statement %d allows %q, which the gateway policy may not hold", i, a)
			}
			for _, f := range forbidden {
				if strings.EqualFold(a, f) {
					t.Errorf("statement %d allows %s", i, f)
				}
			}
			if strings.Contains(a, "*") {
				t.Errorf("statement %d has wildcard action %q", i, a)
			}
			if a == "s3:DeleteObject" {
				for _, r := range res {
					if !strings.HasSuffix(r, "/locks/*") {
						t.Errorf("statement %d: s3:DeleteObject on %q, only <prefix>/*/locks/* is allowed", i, r)
					}
				}
			}
		}
	}
	// the admin policy is where those rights live
	admin := pol[adminUser]
	if len(admin) != 1 {
		t.Fatalf("the admin user has %d statements, want 1", len(admin))
	}
	if got := stringList(t, admin[0]["Action"]); len(got) != 1 || got[0] != "s3:*" {
		t.Errorf("admin policy actions = %v, want [s3:*]", got)
	}
}

func TestS3InitEnablesVersioningBeforePolicy(t *testing.T) {
	script := readDeploy(t, "compose", "s3-init.sh")
	mb := strings.Index(script, `must "creating the bucket"`)
	ver := strings.Index(script, `must "enabling versioning" PUT "/$BUCKET?versioning="`)
	read := strings.Index(script, `grep -q '<Status>Enabled</Status>' "$TMP/answer"`)
	pol := strings.Index(script, `must "setting the bucket policy"`)
	if mb < 0 || !(mb < ver && ver < read && read < pol) {
		t.Fatalf("order wrong: bucket %d, versioning %d, read back %d, policy %d", mb, ver, read, pol)
	}
	// "must" stops the script on a failure; nothing on that line may swallow it
	line, _, _ := strings.Cut(script[ver:], "\n")
	if strings.Contains(line, "||") {
		t.Errorf("versioning failure is swallowed: %s", line)
	}
	if !strings.Contains(script, "NoncurrentVersionExpiration") {
		t.Error("s3-init.sh has no non-current-version lifecycle example")
	}
}

func TestDocsStateVersioningIsRequired(t *testing.T) {
	for name, src := range map[string]string{
		"compose/README.md":       readDeploy(t, "compose", "README.md"),
		"rclone/gateway-flags.md": readDeploy(t, "rclone", "gateway-flags.md"),
	} {
		for _, want := range []string{"REQUIRED", "versioning", "Wasabi", "Backblaze B2", "IDrive e2", "AWS", "MinIO",
			"s3:DeleteObjectVersion", "s3:PutLifecycleConfiguration", "s3:PutBucketVersioning", "s3:BypassGovernanceRetention",
			"admin", "L-GOV-1", "M9"} {
			if !strings.Contains(src, want) {
				t.Errorf("%s does not mention %q", name, want)
			}
		}
	}
	conf := readDeploy(t, "compose", "rclone.conf.example")
	store := strings.Index(conf, "\n[store]\n")
	if store < 0 || !strings.Contains(conf[:store], "SCOPE THIS CREDENTIAL") || !strings.Contains(conf[:store], "s3:DeleteObjectVersion") {
		t.Error("rclone.conf.example has no credential-scoping comment before [store]")
	}
}
