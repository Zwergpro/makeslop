package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Zwergpro/makeslop/internal/config"
	"github.com/Zwergpro/makeslop/internal/projectconfig"
)

func newFakeStatusDeps(daemonDown bool, imageMissing bool) dockerDeps {
	fc := newFakeDocker(0, false) // TTY irrelevant for status
	if daemonDown {
		fc.PingErr = errors.New("connection refused")
	}
	fc.ImageMissing = imageMissing
	return depsFrom(fc)
}

func newFakeStatusDepsWithImageErr(imageErr error) dockerDeps {
	fc := newFakeDocker(0, false)
	fc.ImageErr = imageErr
	return depsFrom(fc)
}

// All checks pass → exit 0, ready.
func TestStatus_AllGreen_ExitsZero(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	pwd := t.TempDir()
	t.Chdir(pwd)

	initWithImage(t, baseDir)

	deps := newFakeStatusDeps(false, false)

	_, stderr, err := runCmdWithDeps(t, baseDir, deps, "status")
	if err != nil {
		t.Errorf("status should exit 0 when all checks pass; err=%v stderr=%q", err, stderr)
	}
	if !strings.Contains(stderr, "ready") {
		t.Errorf("stderr missing 'ready' verdict: %q", stderr)
	}
	if strings.Contains(stderr, "not ready") {
		t.Errorf("all-green status must not contain 'not ready': %q", stderr)
	}
}

// Daemon down → exit non-zero, daemon failure reported.
func TestStatus_DaemonDown_ExitsNonZero(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	pwd := t.TempDir()
	t.Chdir(pwd)

	initWithImage(t, baseDir)

	deps := newFakeStatusDeps(true, false)

	_, stderr, err := runCmdWithDeps(t, baseDir, deps, "status")
	if err == nil {
		t.Fatalf("status should exit non-zero when daemon is down; stderr=%q", stderr)
	}
	if !errors.Is(err, errSilent) {
		t.Errorf("expected errSilent, got %v", err)
	}
	if !strings.Contains(stderr, "not ready") {
		t.Errorf("stderr missing 'not ready': %q", stderr)
	}
	if !strings.Contains(stderr, "daemon") {
		t.Errorf("stderr missing 'daemon' check: %q", stderr)
	}
}

func TestStatus_ImageMissing_ExitsNonZero(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	pwd := t.TempDir()
	t.Chdir(pwd)

	initWithImage(t, baseDir)

	deps := newFakeStatusDeps(false, true)

	_, stderr, err := runCmdWithDeps(t, baseDir, deps, "status")
	if err == nil {
		t.Fatalf("status should exit non-zero when image is missing; stderr=%q", stderr)
	}
	if !errors.Is(err, errSilent) {
		t.Errorf("expected errSilent, got %v", err)
	}
	if !strings.Contains(stderr, "not ready") {
		t.Errorf("stderr missing 'not ready': %q", stderr)
	}
	if !strings.Contains(stderr, `image "test-img" not found locally — build or pull it (e.g. 'docker pull test-img')`) {
		t.Errorf("stderr missing 'docker pull' hint: %q", stderr)
	}
}

// ImageExists returns an error (not just "missing") → exit non-zero, error detail shown.
func TestStatus_ImageCheckError_ExitsNonZero(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	pwd := t.TempDir()
	t.Chdir(pwd)

	initWithImage(t, baseDir)

	deps := newFakeStatusDepsWithImageErr(errors.New("transport error: dial tcp"))

	_, stderr, err := runCmdWithDeps(t, baseDir, deps, "status")
	if err == nil {
		t.Fatalf("status should exit non-zero when image check errors; stderr=%q", stderr)
	}
	if !errors.Is(err, errSilent) {
		t.Errorf("expected errSilent, got %v", err)
	}
	if !strings.Contains(stderr, "not ready") {
		t.Errorf("stderr missing 'not ready': %q", stderr)
	}
	if !strings.Contains(stderr, "error checking image") {
		t.Errorf("stderr missing 'error checking image' detail: %q", stderr)
	}
}

// Unregistered workspace → exit non-zero, init hint.
func TestStatus_WorkspaceNotRegistered_ExitsNonZero(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	pwd := t.TempDir()
	t.Chdir(pwd) // no init

	deps := newFakeStatusDeps(false, false)

	_, stderr, err := runCmdWithDeps(t, baseDir, deps, "status")
	if err == nil {
		t.Fatalf("status should exit non-zero when workspace not registered; stderr=%q", stderr)
	}
	if !errors.Is(err, errSilent) {
		t.Errorf("expected errSilent, got %v", err)
	}
	if !strings.Contains(stderr, "not ready") {
		t.Errorf("stderr missing 'not ready': %q", stderr)
	}
	if !strings.Contains(stderr, "makeslop init") {
		t.Errorf("stderr missing 'makeslop init' hint: %q", stderr)
	}
}

func TestStatus_LegacyVersionKey_BaseConfigOK(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	pwd := t.TempDir()
	t.Chdir(pwd)

	initWithImage(t, baseDir)

	path := filepath.Join(baseDir, config.SettingsFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal settings: %v", err)
	}
	m["version"] = 0
	legacy, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	if err := os.WriteFile(path, legacy, 0o644); err != nil {
		t.Fatalf("write legacy settings: %v", err)
	}

	deps := newFakeStatusDeps(false, false)

	stdout, stderr, statusErr := runCmdWithDeps(t, baseDir, deps, "status", "--json")
	if statusErr != nil {
		t.Errorf("status must be ready with a legacy version key; err=%v stderr=%q", statusErr, stderr)
	}
	var out statusResult
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("unmarshal status json: %v; stdout=%q", err, stdout)
	}
	found := false
	for _, c := range out.Checks {
		if c.Name != "base config" {
			continue
		}
		found = true
		if c.State != checkOK {
			t.Errorf("base config state = %q, want %q (detail=%q)", c.State, checkOK, c.Detail)
		}
		if strings.Contains(c.Detail, "migrate") {
			t.Errorf("base config detail must not mention migrate: %q", c.Detail)
		}
	}
	if !found {
		t.Errorf("status --json missing 'base config' check: %s", stdout)
	}
}

// --json emits {checks:[{name,state,detail}], ready:bool}.
func TestStatus_JSON_Shape(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	pwd := t.TempDir()
	t.Chdir(pwd)

	initWithImage(t, baseDir)

	deps := newFakeStatusDeps(false, false)

	stdout, stderr, cmdErr := runCmdWithDeps(t, baseDir, deps, "status", "--json")
	if cmdErr != nil {
		t.Fatalf("status --json failed unexpectedly: %v; stderr=%q", cmdErr, stderr)
	}

	if stdout == "" {
		t.Fatal("--json output is empty")
	}

	var result statusResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("--json output is not valid JSON: %v\noutput: %s", err, stdout)
	}
	const wantChecks = 6 // daemon, base config, image, workspace, secret scan, network
	if len(result.Checks) != wantChecks {
		t.Errorf("--json result.checks len = %d, want %d (daemon, base config, image, workspace, secret scan, network)",
			len(result.Checks), wantChecks)
	}
	validStates := map[checkState]bool{
		checkOK:   true,
		checkFail: true,
		checkWarn: true,
		checkInfo: true,
	}
	for _, c := range result.Checks {
		if c.Name == "" {
			t.Errorf("check with empty name: %+v", c)
		}
		if !validStates[c.State] {
			t.Errorf("check %q has invalid state %q", c.Name, c.State)
		}
	}
}

// --json ready is false when a blocking check (daemon) fails.
func TestStatus_JSON_ReadyField(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	pwd := t.TempDir()
	t.Chdir(pwd)

	initWithImage(t, baseDir)

	deps := newFakeStatusDeps(true, false)

	// status exits non-zero when a blocking check fails; JSON is still written to stdout.
	stdout, _, _ := runCmdWithDeps(t, baseDir, deps, "status", "--json")

	var result statusResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("--json output is not valid JSON: %v\noutput: %s", err, stdout)
	}
	if result.Ready {
		t.Errorf("--json ready must be false when daemon is down; got true")
	}

	var daemonCheck *statusCheck
	for i := range result.Checks {
		if result.Checks[i].Name == "daemon" {
			daemonCheck = &result.Checks[i]
			break
		}
	}
	if daemonCheck == nil {
		t.Fatalf("--json missing 'daemon' check; got: %+v", result.Checks)
	}
	if daemonCheck.State != checkFail {
		t.Errorf("daemon check state = %q, want %q", daemonCheck.State, checkFail)
	}
}

// Plain (non-TTY) output uses ASCII bracket glyphs, not Unicode. Exercises
// renderChecks directly to avoid PTY coupling.
func TestStatus_PlainOutput_NoGlyphs(t *testing.T) {
	var buf bytes.Buffer
	checks := []statusCheck{
		{Name: "daemon", State: checkOK},
		{Name: "image", State: checkFail, Detail: "image not found"},
		{Name: "workspace", State: checkWarn, Detail: "stale"},
		{Name: "secret scan", State: checkInfo},
	}
	renderChecks(&buf, checks, false, false /* tty=false */)

	out := buf.String()

	if !strings.Contains(out, "[ok]") {
		t.Errorf("plain output missing '[ok]': %q", out)
	}
	if !strings.Contains(out, "[fail]") {
		t.Errorf("plain output missing '[fail]': %q", out)
	}
	if !strings.Contains(out, "[!]") {
		t.Errorf("plain output missing '[!]': %q", out)
	}
	if !strings.Contains(out, "[–]") {
		t.Errorf("plain output missing '[–]': %q", out)
	}

	if strings.Contains(out, "✓") {
		t.Errorf("plain output must not contain '✓': %q", out)
	}
	if strings.Contains(out, "✗") {
		t.Errorf("plain output must not contain '✗': %q", out)
	}

	if !strings.Contains(out, "not ready") {
		t.Errorf("plain output missing 'not ready' verdict: %q", out)
	}
}

// TTY mode uses Unicode glyphs.
func TestStatus_TTYOutput_UsesGlyphs(t *testing.T) {
	var buf bytes.Buffer
	checks := []statusCheck{
		{Name: "daemon", State: checkOK},
		{Name: "image", State: checkOK},
	}
	renderChecks(&buf, checks, true, true /* tty=true */)

	out := buf.String()

	if !strings.Contains(out, "✓") {
		t.Errorf("TTY output missing '✓': %q", out)
	}
	if !strings.Contains(out, "ready") {
		t.Errorf("TTY output missing 'ready' verdict: %q", out)
	}
	if strings.Contains(out, "not ready") {
		t.Errorf("all-green TTY output must not contain 'not ready': %q", out)
	}
}

// status is exempt from the home-dir guard.
func TestStatus_ExemptFromHomeGuard(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", evalSymlinks(t, tmpHome))

	outsidePwd := t.TempDir()
	t.Chdir(outsidePwd)

	baseDir := t.TempDir()

	deps := newFakeStatusDeps(false, false)

	_, stderr, err := runCmdWithDeps(t, baseDir, deps, "status")
	// May fail for daemon/image/workspace reasons, but never home-dir.
	if err != nil && strings.Contains(stderr, "refusing to run from") {
		t.Errorf("status must not apply the home-dir guard; stderr=%q", stderr)
	}
}

// status is CI/pipe-safe: no TTY required.
func TestStatus_ExemptFromTTYRequirement(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	pwd := t.TempDir()
	t.Chdir(pwd)

	initWithImage(t, baseDir)
	deps := newFakeStatusDeps(false, false)

	_, stderr, err := runCmdWithDeps(t, baseDir, deps, "status")
	if err != nil {
		// Any failure is fine except a TTY-related one.
		if strings.Contains(stderr, "TTY") || strings.Contains(stderr, "tty") {
			t.Errorf("status must not require a TTY; err=%v stderr=%q", err, stderr)
		}
	}
}

func TestStatus_ListedInHelp(t *testing.T) {
	baseDir := t.TempDir()

	stdout, stderr, err := runCmd(t, baseDir)
	if err != nil {
		t.Fatalf("bare makeslop should exit 0; err=%v stderr=%q", err, stderr)
	}
	if !strings.Contains(stdout, "\n  status ") {
		t.Errorf("stdout missing '\\n  status ' command entry: %q", stdout)
	}
}

// A projectconfig.Load failure warns on the secret-scan row and fails the
// network row: run rejects the same file, so status must not report ready.
func TestStatus_Check5_PCErrShowsWarn(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	pwd := t.TempDir()
	t.Chdir(pwd)

	initWithImage(t, baseDir)
	resolvedPwd := evalSymlinks(t, pwd)

	// Stale network: block that projectconfig.Load rejects.
	staleYAML := "exclude:\n  dirs: []\n  files: []\nnetwork:\n  proxy:\n    address: 10.0.0.5:3128\n"
	if err := os.WriteFile(filepath.Join(resolvedPwd, projectconfig.Filename), []byte(staleYAML), 0o644); err != nil {
		t.Fatalf("write stale yaml: %v", err)
	}

	deps := newFakeStatusDeps(false, false)

	_, stderr, err := runCmdWithDeps(t, baseDir, deps, "status")
	if !errors.Is(err, errSilent) {
		t.Errorf("invalid .makeslop.yaml must make status not ready; err=%v stderr=%q", err, stderr)
	}
	if !strings.Contains(stderr, "cannot check — .makeslop.yaml not loaded (see secret scan)") {
		t.Errorf("stderr missing network invalid-config detail: %q", stderr)
	}
	if !strings.Contains(stderr, "secret scan") {
		t.Errorf("stderr missing 'secret scan' check line: %q", stderr)
	}
	if !strings.Contains(stderr, ".makeslop.yaml") {
		t.Errorf("stderr missing .makeslop.yaml reference in scan warn: %q", stderr)
	}
}

// A KEY: value entry directly under environments: warns with the static: hint
// on the secret-scan row and fails the network row (not ready).
func TestStatus_Check5_FlatEnvironmentsShowsWarnWithHint(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	pwd := t.TempDir()
	t.Chdir(pwd)

	initWithImage(t, baseDir)
	resolvedPwd := evalSymlinks(t, pwd)

	flatYAML := "environments:\n  NODE_ENV: production\n"
	if err := os.WriteFile(filepath.Join(resolvedPwd, projectconfig.Filename), []byte(flatYAML), 0o644); err != nil {
		t.Fatalf("write flat yaml: %v", err)
	}

	deps := newFakeStatusDeps(false, false)

	_, stderr, err := runCmdWithDeps(t, baseDir, deps, "status")
	if !errors.Is(err, errSilent) {
		t.Errorf("invalid .makeslop.yaml must make status not ready; err=%v stderr=%q", err, stderr)
	}
	if !strings.Contains(stderr, "cannot check — .makeslop.yaml not loaded (see secret scan)") {
		t.Errorf("stderr missing network invalid-config detail: %q", stderr)
	}
	if !strings.Contains(stderr, "cannot read .makeslop.yaml") {
		t.Errorf("stderr missing 'cannot read .makeslop.yaml' warn: %q", stderr)
	}
	if !strings.Contains(stderr, "variables must be listed under environments.static") {
		t.Errorf("stderr missing environments.static hint: %q", stderr)
	}
}

// A security.Scan error (check 5) is non-blocking: warn, status stays ready.
// Induced by an unreadable subdir that fails WalkDir.
func TestStatus_Check5_ScanErrShowsWarn(t *testing.T) {
	skipNonPOSIX(t, "chmod 0000 requires POSIX")
	if os.Getuid() == 0 {
		t.Skip("root bypasses permission checks")
	}
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	pwd := t.TempDir()
	t.Chdir(pwd)

	initWithImage(t, baseDir)
	resolvedPwd := evalSymlinks(t, pwd)

	unreadable := filepath.Join(resolvedPwd, "secrets")
	if err := os.Mkdir(unreadable, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// A scan pattern so Scan actually walks.
	yamlContent := "exclude:\n  scan:\n    patterns:\n      - \"*.env\"\n    skip-dirs: []\n  dirs: []\n  files: []\n"
	if err := os.WriteFile(filepath.Join(resolvedPwd, projectconfig.Filename), []byte(yamlContent), 0o644); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	if err := os.Chmod(unreadable, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o755) })

	deps := newFakeStatusDeps(false, false)

	_, stderr, err := runCmdWithDeps(t, baseDir, deps, "status")
	if err != nil {
		t.Errorf("scan error must be non-blocking (warn), not blocking; err=%v stderr=%q", err, stderr)
	}
	if !strings.Contains(stderr, "scan error") {
		t.Errorf("stderr missing 'scan error' indicator for failed scan; stderr=%q", stderr)
	}
	if !strings.Contains(stderr, "secret scan") {
		t.Errorf("stderr missing 'secret scan' check name; stderr=%q", stderr)
	}
}

// When the scan finds masked files, check 5 shows OK with "will mask N file(s)".
func TestStatus_Check5_MaskedFilesShowsOKWithCount(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	pwd := t.TempDir()
	t.Chdir(pwd)

	initWithImage(t, baseDir)
	resolvedPwd := evalSymlinks(t, pwd)

	secretFile := filepath.Join(resolvedPwd, ".env")
	if err := os.WriteFile(secretFile, []byte("SECRET=val"), 0o644); err != nil {
		t.Fatalf("write secret file: %v", err)
	}

	deps := newFakeStatusDeps(false, false)

	_, stderr, err := runCmdWithDeps(t, baseDir, deps, "status")
	if err != nil {
		t.Errorf("status must be ready when masked files found; err=%v stderr=%q", err, stderr)
	}
	if !strings.Contains(stderr, "will mask") {
		t.Errorf("stderr missing 'will mask' detail: %q", stderr)
	}
	if !strings.Contains(stderr, "file(s)") {
		t.Errorf("stderr missing 'file(s)' in mask count: %q", stderr)
	}
}

func TestStatus_RenderReadyVerdict(t *testing.T) {
	var buf bytes.Buffer
	checks := []statusCheck{
		{Name: "daemon", State: checkOK},
		{Name: "image", State: checkOK},
	}
	renderChecks(&buf, checks, true, false)

	out := buf.String()
	if !strings.Contains(out, "ready") {
		t.Errorf("ready verdict missing: %q", out)
	}
	if strings.Contains(out, "not ready") {
		t.Errorf("ready path must not contain 'not ready': %q", out)
	}
}

// Corrupt settings → base-config check fails; workspace check shows
// "cannot check — settings unreadable" rather than a redundant parse error.
func TestStatus_CorruptSettings_WorkspaceShowsCannotCheck(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	pwd := t.TempDir()
	t.Chdir(pwd)

	// Write corrupt settings (no prior init).
	if err := os.WriteFile(filepath.Join(baseDir, config.SettingsFile), []byte("{not json"), 0o644); err != nil {
		t.Fatalf("write corrupt settings: %v", err)
	}

	deps := newFakeStatusDeps(false, false)

	_, stderr, err := runCmdWithDeps(t, baseDir, deps, "status")
	if err == nil {
		t.Fatalf("status should exit non-zero with corrupt settings; stderr=%q", stderr)
	}
	if !strings.Contains(stderr, "cannot check") {
		t.Errorf("workspace check must show 'cannot check' when settings are unreadable: %q", stderr)
	}
	// Ensure the base-config check (not workspace) shows the parse error.
	if !strings.Contains(stderr, "base config") {
		t.Errorf("stderr must mention 'base config' check: %q", stderr)
	}
}

func TestStatus_CorruptSettings_DaemonDown_ImageShowsSettingsUnreadable(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	t.Chdir(t.TempDir())
	if err := os.WriteFile(filepath.Join(baseDir, config.SettingsFile), []byte("{not json"), 0o644); err != nil {
		t.Fatalf("write corrupt settings: %v", err)
	}

	check, result, err := statusJSONCheck(t, baseDir, newFakeStatusDeps(true, false), "image")
	assertNotReady(t, result, err)
	if check.State != checkFail || check.Detail != "cannot check — settings unreadable" {
		t.Errorf("image check = %+v, want settings-unreadable fail", check)
	}
}

// TestStatus_CheckOrdering verifies that the six status checks appear in the
// documented order: daemon → base config → image → workspace → secret scan → network.
// Reordering the checks in runStatus would break the first-failing-check remedy
// logic and CI integrations that parse the JSON by index.
func TestStatus_CheckOrdering(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	pwd := t.TempDir()
	t.Chdir(pwd)

	initWithImage(t, baseDir)

	deps := newFakeStatusDeps(false, false)

	stdout, stderr, cmdErr := runCmdWithDeps(t, baseDir, deps, "status", "--json")
	if cmdErr != nil {
		t.Fatalf("status --json failed unexpectedly: %v; stderr=%q", cmdErr, stderr)
	}

	var result statusResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("--json output not valid JSON: %v\noutput: %s", err, stdout)
	}

	wantOrder := []string{"daemon", "base config", "image", "workspace", "secret scan", "network"}
	if len(result.Checks) != len(wantOrder) {
		t.Fatalf("want %d checks, got %d: %v", len(wantOrder), len(result.Checks), result.Checks)
	}
	for i, want := range wantOrder {
		if result.Checks[i].Name != want {
			t.Errorf("check[%d].Name = %q, want %q (full order: %v)",
				i, result.Checks[i].Name, want, result.Checks)
		}
	}
}

// ── checkList unit tests ──────────────────────────────────────────────────────

// ok appends an ok check; ready stays true.
func TestCheckList_Ok_AppendsAndStaysReady(t *testing.T) {
	cl := &checkList{}
	cl.ok("daemon", "")
	if !cl.ready() {
		t.Errorf("ok() must not clear ready")
	}
	if len(cl.checks) != 1 {
		t.Fatalf("want 1 check, got %d", len(cl.checks))
	}
	if cl.checks[0].State != checkOK {
		t.Errorf("state = %q, want %q", cl.checks[0].State, checkOK)
	}
	if cl.checks[0].Name != "daemon" {
		t.Errorf("name = %q, want %q", cl.checks[0].Name, "daemon")
	}
}

// fail appends a fail check and clears ready.
func TestCheckList_Fail_ClearsReady(t *testing.T) {
	cl := &checkList{}
	cl.ok("daemon", "")
	cl.fail("image", "run 'docker pull x'")
	if cl.ready() {
		t.Errorf("fail() must clear ready")
	}
	if len(cl.checks) != 2 {
		t.Fatalf("want 2 checks, got %d", len(cl.checks))
	}
	if cl.checks[1].State != checkFail {
		t.Errorf("state = %q, want %q", cl.checks[1].State, checkFail)
	}
	if cl.checks[1].Detail != "run 'docker pull x'" {
		t.Errorf("detail = %q, want %q", cl.checks[1].Detail, "run 'docker pull x'")
	}
}

// warn appends a warn check but does NOT clear ready.
func TestCheckList_Warn_NonBlocking(t *testing.T) {
	cl := &checkList{}
	cl.warn("workspace", "not initialised")
	if !cl.ready() {
		t.Errorf("warn() must not clear ready")
	}
	if cl.checks[0].State != checkWarn {
		t.Errorf("state = %q, want %q", cl.checks[0].State, checkWarn)
	}
}

// info appends an info check; ready unchanged.
func TestCheckList_Info_NonBlocking(t *testing.T) {
	cl := &checkList{}
	cl.info("secret scan")
	if !cl.ready() {
		t.Errorf("info() must not clear ready")
	}
	if cl.checks[0].State != checkInfo {
		t.Errorf("state = %q, want %q", cl.checks[0].State, checkInfo)
	}
	if cl.checks[0].Detail != "" {
		t.Errorf("info() must not set Detail, got %q", cl.checks[0].Detail)
	}
}

// ready is cleared by the first fail and stays false across subsequent calls.
func TestCheckList_ReadyClearedByFirstFail(t *testing.T) {
	cl := &checkList{}
	cl.fail("daemon", "down")
	cl.ok("image", "")   // subsequent ok does not restore ready
	cl.warn("scan", "x") // subsequent warn does not restore ready
	if cl.ready() {
		t.Errorf("ready must stay false after fail()")
	}
}

// The "not ready" verdict names the first failing check's remedy only.
func TestStatus_RenderNotReadyVerdict(t *testing.T) {
	var buf bytes.Buffer
	checks := []statusCheck{
		{Name: "daemon", State: checkFail, Detail: "run 'docker info'"},
		{Name: "image", State: checkFail, Detail: "run 'docker pull x'"},
	}
	renderChecks(&buf, checks, false, false)

	out := buf.String()
	if !strings.Contains(out, "not ready") {
		t.Errorf("verdict missing 'not ready': %q", out)
	}
	if !strings.Contains(out, "run 'docker info'") {
		t.Errorf("verdict must name first failing check remedy: %q", out)
	}
	// The second check's remedy may appear in its detail line but not the verdict line.
	if strings.Contains(out, "run 'docker pull x'") {
		lines := strings.Split(strings.TrimSpace(out), "\n")
		lastLine := lines[len(lines)-1]
		if strings.Contains(lastLine, "run 'docker pull x'") {
			t.Errorf("verdict line must only mention first failing check remedy; got: %q", lastLine)
		}
	}
}

func statusJSONCheck(t *testing.T, baseDir string, deps dockerDeps, name string, args ...string) (statusCheck, statusResult, error) {
	t.Helper()
	stdout, stderr, cmdErr := runCmdWithDeps(t, baseDir, deps, append([]string{"status", "--json"}, args...)...)
	var result statusResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("--json output is not valid JSON: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	for _, c := range result.Checks {
		if c.Name == name {
			return c, result, cmdErr
		}
	}
	t.Fatalf("--json missing %q check; got: %+v", name, result.Checks)
	return statusCheck{}, result, cmdErr
}

func assertNotReady(t *testing.T, result statusResult, err error) {
	t.Helper()
	if !errors.Is(err, errSilent) {
		t.Errorf("expected errSilent, got %v", err)
	}
	if result.Ready {
		t.Errorf("ready must be false")
	}
}

const noImageDetail = "no image configured — run 'makeslop config set image <ref>' or pass -i/--image"

func TestStatus_ImageUnset_FailsWithConfigSetHint(t *testing.T) {
	for _, daemonDown := range []bool{false, true} {
		t.Run(fmt.Sprintf("daemonDown=%v", daemonDown), func(t *testing.T) {
			setHomeToTestParent(t)
			baseDir := t.TempDir()
			t.Chdir(t.TempDir())
			if _, stderr, err := runCmd(t, baseDir, "init"); err != nil {
				t.Fatalf("init failed: %v; stderr=%q", err, stderr)
			}

			fc := newFakeDocker(0, false)
			if daemonDown {
				fc.PingErr = errors.New("connection refused")
			}
			check, result, err := statusJSONCheck(t, baseDir, depsFrom(fc), "image")
			assertNotReady(t, result, err)
			if check.State != checkFail || check.Detail != noImageDetail {
				t.Errorf("image check = %+v, want fail %q", check, noImageDetail)
			}
			if fc.ImageChecked != "" {
				t.Errorf("ImageExists must not be called without an image; got %q", fc.ImageChecked)
			}
		})
	}
}

func TestStatus_ImageUnset_JSONNotReady(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	t.Chdir(t.TempDir())
	if _, stderr, err := runCmd(t, baseDir, "init"); err != nil {
		t.Fatalf("init failed: %v; stderr=%q", err, stderr)
	}

	check, result, err := statusJSONCheck(t, baseDir, newFakeStatusDeps(false, false), "image")
	assertNotReady(t, result, err)
	if check.Detail != noImageDetail {
		t.Errorf("image detail = %q, want %q", check.Detail, noImageDetail)
	}

	_, stderr, err := runCmdWithDeps(t, baseDir, newFakeStatusDeps(false, false), "status")
	if !errors.Is(err, errSilent) {
		t.Errorf("expected errSilent, got %v", err)
	}
	if !strings.Contains(stderr, "not ready — "+noImageDetail) {
		t.Errorf("verdict must name the config-set hint: %q", stderr)
	}
}

func TestStatus_ImageMissing_JSONPullHint(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	t.Chdir(t.TempDir())
	initWithImage(t, baseDir)

	check, result, err := statusJSONCheck(t, baseDir, newFakeStatusDeps(false, true), "image")
	assertNotReady(t, result, err)
	want := `image "test-img" not found locally — build or pull it (e.g. 'docker pull test-img')`
	if check.State != checkFail || check.Detail != want {
		t.Errorf("image check = %+v, want fail %q", check, want)
	}
}

func TestStatus_ImageFlag_OverridesSettings(t *testing.T) {
	for _, flag := range []string{"-i", "--image"} {
		t.Run(flag, func(t *testing.T) {
			setHomeToTestParent(t)
			baseDir := t.TempDir()
			t.Chdir(t.TempDir())
			initWithImage(t, baseDir)

			fc := newFakeDocker(0, false)
			check, result, err := statusJSONCheck(t, baseDir, depsFrom(fc), "image", flag, "other:tag")
			if err != nil || !result.Ready {
				t.Errorf("status must be fully ready: err=%v ready=%v checks=%+v", err, result.Ready, result.Checks)
			}
			if check.State != checkOK {
				t.Errorf("image check = %+v, want ok", check)
			}
			if fc.ImageChecked != "other:tag" {
				t.Errorf("ImageExists ref = %q, want %q", fc.ImageChecked, "other:tag")
			}
		})
	}
}

func TestStatus_ImageFlag_Invalid(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	t.Chdir(t.TempDir())
	initWithImage(t, baseDir)

	fc := newFakeDocker(0, false)
	check, result, _ := statusJSONCheck(t, baseDir, depsFrom(fc), "image", "-i", "MyImage")
	if result.Ready || check.State != checkFail || !strings.Contains(check.Detail, "invalid image reference") {
		t.Errorf("image check = %+v, want fail with invalid image reference", check)
	}
	if fc.ImageChecked != "" {
		t.Errorf("ImageExists must not be called; got ref %q", fc.ImageChecked)
	}
}

func TestStatus_ImageFlag_SettingsAbsent(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	t.Chdir(t.TempDir())

	fc := newFakeDocker(0, false)
	check, result, err := statusJSONCheck(t, baseDir, depsFrom(fc), "image", "-i", "flag-img")
	assertNotReady(t, result, err) // base config still fails
	if check.State != checkOK {
		t.Errorf("image check = %+v, want ok", check)
	}
	if fc.ImageChecked != "flag-img" {
		t.Errorf("ImageExists ref = %q, want %q", fc.ImageChecked, "flag-img")
	}
}

func TestStatus_ImageFlag_SettingsCorrupt(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	t.Chdir(t.TempDir())
	if err := os.WriteFile(filepath.Join(baseDir, config.SettingsFile), []byte("{not json"), 0o644); err != nil {
		t.Fatalf("write corrupt settings: %v", err)
	}

	fc := newFakeDocker(0, false)
	fc.ImageMissing = true
	check, result, err := statusJSONCheck(t, baseDir, depsFrom(fc), "image", "-i", "flag-img")
	assertNotReady(t, result, err)
	want := `image "flag-img" not found locally — build or pull it (e.g. 'docker pull flag-img')`
	if check.State != checkFail || check.Detail != want {
		t.Errorf("image check = %+v, want fail %q", check, want)
	}
	if fc.ImageChecked != "flag-img" {
		t.Errorf("ImageExists ref = %q, want %q", fc.ImageChecked, "flag-img")
	}
}

func TestStatus_ImageFlag_DaemonDown(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	t.Chdir(t.TempDir())

	fc := newFakeDocker(0, false)
	fc.PingErr = errors.New("connection refused")
	check, result, err := statusJSONCheck(t, baseDir, depsFrom(fc), "image", "-i", "flag-img")
	assertNotReady(t, result, err)
	if check.State != checkFail || check.Detail != "cannot check — daemon unreachable" {
		t.Errorf("image check = %+v, want daemon-unreachable fail", check)
	}
	if fc.ImageChecked != "" {
		t.Errorf("ImageExists must not be called with the daemon down; got %q", fc.ImageChecked)
	}
}

func TestStatus_SettingsAbsent_NoFlag_NoImageHint(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	t.Chdir(t.TempDir())

	fc := newFakeDocker(0, false)
	check, result, err := statusJSONCheck(t, baseDir, depsFrom(fc), "image")
	assertNotReady(t, result, err)
	if check.State != checkFail || check.Detail != noImageDetail {
		t.Errorf("image check = %+v, want fail %q", check, noImageDetail)
	}
	if fc.ImageChecked != "" {
		t.Errorf("ImageExists must not be called without an image; got %q", fc.ImageChecked)
	}
}

func TestStatus_SettingsUnstatable_ImageShowsSettingsUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	t.Chdir(t.TempDir())
	initWithImage(t, baseDir)
	if err := os.Chmod(baseDir, 0o000); err != nil {
		t.Fatalf("chmod baseDir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(baseDir, 0o755) })

	fc := newFakeDocker(0, false)
	check, result, err := statusJSONCheck(t, baseDir, depsFrom(fc), "image")
	assertNotReady(t, result, err)
	if check.State != checkFail || check.Detail != "cannot check — settings unreadable" {
		t.Errorf("image check = %+v, want settings-unreadable fail", check)
	}
	if fc.ImageChecked != "" {
		t.Errorf("ImageExists must not be called; got %q", fc.ImageChecked)
	}
}

func TestStatus_WhitespaceImage_TreatedAsUnset(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	t.Chdir(t.TempDir())
	if _, stderr, err := runCmd(t, baseDir, "init"); err != nil {
		t.Fatalf("init failed: %v; stderr=%q", err, stderr)
	}
	writeWhitespaceImage(t, baseDir)

	check, result, err := statusJSONCheck(t, baseDir, newFakeStatusDeps(false, false), "image")
	assertNotReady(t, result, err)
	if check.State != checkFail || check.Detail != noImageDetail {
		t.Errorf("image check = %+v, want fail %q", check, noImageDetail)
	}
}

func TestStatusProfile(t *testing.T) {
	t.Run("image precedence", func(t *testing.T) {
		for _, tt := range []struct {
			name, cli, project, global, want string
			join, alternate                  bool
		}{
			{name: "CLI wins", cli: "cli:dev", project: "project:dev", global: "global:dev", want: "cli:dev"},
			{name: "project wins", cli: "  ", project: "project:dev", global: "global:dev", want: "project:dev"},
			{name: "global fallback", project: "  ", global: "global:dev", want: "global:dev"},
			{name: "project without global", project: "project:dev", want: "project:dev"},
			{
				name: "alternate image", alternate: true,
				project: "project:dev", global: "global:dev", want: "project:dev",
			},
			{name: "CLI without global or project", cli: "cli:dev", want: "cli:dev"},
			{name: "no image"},
			{name: "join does not supply image", join: true},
		} {
			t.Run(tt.name, func(t *testing.T) {
				mainYAML := "image: '" + tt.project + "'\n"
				if tt.join {
					mainYAML += "join: ['../lib:ro']\n"
				}

				f := setupJoinRun(t, mainYAML, "image: project:dev\n")
				settings, err := config.Load(f.baseDir)
				if err != nil {
					t.Fatal(err)
				}

				settings.Image = tt.global
				if err := config.Save(f.baseDir, settings); err != nil {
					t.Fatal(err)
				}

				args := []string{"-i", tt.cli}
				if tt.alternate {
					writeFile(t, filepath.Join(f.app, projectconfig.Filename), "exclude: [\n")
					writeFile(t, filepath.Join(f.app, "dev.yaml"), mainYAML)
					args = append(args, "-c", "dev.yaml")
				}

				fc := newFakeDocker(0, false)
				check, result, err := statusJSONCheck(t, f.baseDir, depsFrom(fc), "image", args...)
				if fc.ImageChecked != tt.want {
					t.Errorf("ImageExists ref = %q, want %q", fc.ImageChecked, tt.want)
				}

				if tt.want == "" {
					assertNotReady(t, result, err)
					if check.State != checkFail || check.Detail != noImageDetail {
						t.Errorf("image check = %+v, want fail %q", check, noImageDetail)
					}

					return
				}

				if err != nil || !result.Ready || check.State != checkOK {
					t.Errorf("status must be ready with an OK image check; err=%v checks=%+v", err, result.Checks)
				}
			})
		}
	})

	t.Run("selected scan and network", func(t *testing.T) {
		base, root, _ := runCacheFixture(t)
		writeCacheConfig(t, root, "image: global:dev\nnetworks: [default-net]\n")
		writeFile(t, filepath.Join(root, "secret.dev"), "fixture")
		writeFile(t, filepath.Join(root, "ignored", "secret.dev"), "fixture")
		writeFile(t, filepath.Join(root, "sub", "dev.yaml"), `image: project:dev
exclude:
  scan:
    patterns: ['*.dev']
    skip-dirs: [ignored]
networks: [dev-net]
`)
		t.Chdir(filepath.Join(root, "sub"))

		fc := newFakeDocker(0, false)
		fc.Networks = map[string]bool{"dev-net": true}

		network, result, err := statusJSONCheck(t, base, depsFrom(fc), "network", "--config", "dev.yaml")
		if err != nil || !result.Ready {
			t.Fatalf("selected profile should be ready; err=%v checks=%+v", err, result.Checks)
		}

		if fc.ImageChecked != "project:dev" {
			t.Errorf("ImageExists ref = %q, want project:dev", fc.ImageChecked)
		}

		if !slices.Equal(fc.NetworksInspected, []string{"dev-net"}) {
			t.Errorf("NetworkExists calls = %v, want [dev-net]", fc.NetworksInspected)
		}

		if network.State != checkOK || network.Detail != "networks: dev-net" {
			t.Errorf("network check = %+v, want OK for dev-net", network)
		}

		names := make([]string, 0, len(result.Checks))
		for _, check := range result.Checks {
			names = append(names, check.Name)

			if check.Name == "secret scan" && (check.State != checkOK || check.Detail != "will mask 1 file(s)") {
				t.Errorf("secret scan check = %+v, want OK and one masked file", check)
			}
		}

		want := []string{"daemon", "base config", "image", "workspace", "secret scan", "network"}
		if !slices.Equal(names, want) {
			t.Errorf("check order = %v, want %v", names, want)
		}
	})

	for _, name := range []string{"missing.yaml", "invalid.yaml"} {
		t.Run(name, func(t *testing.T) {
			base, root, _ := runCacheFixture(t)
			writeFile(t, filepath.Join(root, "invalid.yaml"), "image: 'not an image'\n")

			fc := newFakeDocker(0, false)
			network, result, err := statusJSONCheck(t, base, depsFrom(fc), "network", "-c", name, "-i", "cli:dev")
			assertNotReady(t, result, err)

			wantNetwork := "cannot check — " + name + " not loaded (see secret scan)"
			if network.State != checkFail || network.Detail != wantNetwork {
				t.Errorf("network check = %+v, want fail %q", network, wantNetwork)
			}

			hasScanWarning := slices.ContainsFunc(result.Checks, func(check statusCheck) bool {
				return check.Name == "secret scan" && check.State == checkWarn &&
					strings.Contains(check.Detail, "cannot read "+name+":")
			})
			if !hasScanWarning {
				t.Errorf("want secret scan warning naming %s; checks=%+v", name, result.Checks)
			}

			if fc.ImageChecked != "" {
				t.Errorf("ImageExists must not run with an invalid profile; got ref %q", fc.ImageChecked)
			}
		})
	}
}

// ── network row ───────────────────────────────────────────────────────────────

const (
	netContainerMissingHint = `network_mode: container "proxy" not found — start it first; ` +
		`compose names containers <project>-<service>-1 unless container_name is set (check 'docker ps')`
	netContainerStoppedHint = `network_mode: container "proxy" is not running (stopped, paused or restarting) — start or unpause it (check 'docker ps -a')`
	netNetworkMissingHint   = `networks: network "b" not found — create it with 'docker network create b'; ` +
		`compose prefixes networks with <project>_ (check 'docker network ls')`
)

func TestStatus_NetworkRow(t *testing.T) {
	tests := []struct {
		name       string
		yaml       string // "" → leave the init scaffold in place
		setup      func(f *fakeDocker)
		state      checkState
		detail     string
		containers []string // expected ContainerRunning calls
		networks   []string // expected NetworkExists calls
	}{
		{name: "unset", state: checkInfo},
		{name: "empty mode", yaml: "network_mode: \"\"\n", state: checkInfo},
		{name: "bridge", yaml: "network_mode: bridge\n", state: checkOK, detail: "bridge"},
		{name: "host", yaml: "network_mode: host\n", state: checkOK, detail: "host"},
		{name: "none", yaml: "network_mode: none\n", state: checkOK, detail: "none"},
		{name: "default", yaml: "network_mode: default\n", state: checkOK, detail: "default"},
		{
			name: "container running", yaml: "network_mode: \"container:proxy\"\n",
			setup: func(f *fakeDocker) { f.Containers = map[string]bool{"proxy": true} },
			state: checkOK, detail: "container:proxy", containers: []string{"proxy"},
		},
		{
			name: "container missing", yaml: "network_mode: \"container:proxy\"\n",
			state: checkFail, detail: netContainerMissingHint, containers: []string{"proxy"},
		},
		{
			name: "container stopped", yaml: "network_mode: \"container:proxy\"\n",
			setup: func(f *fakeDocker) { f.Containers = map[string]bool{"proxy": false} },
			state: checkFail, detail: netContainerStoppedHint, containers: []string{"proxy"},
		},
		{
			name: "container inspect error", yaml: "network_mode: \"container:proxy\"\n",
			setup: func(f *fakeDocker) { f.ContainerErr = errors.New("boom") },
			state: checkFail, detail: `network_mode: check container "proxy": boom`,
			containers: []string{"proxy"},
		},
		{
			name: "custom mode present", yaml: "network_mode: mynet\n",
			setup: func(f *fakeDocker) { f.Networks = map[string]bool{"mynet": true} },
			state: checkOK, detail: "mynet", networks: []string{"mynet"},
		},
		{
			name: "networks present", yaml: "networks: [a, b]\n",
			setup: func(f *fakeDocker) { f.Networks = map[string]bool{"a": true, "b": true} },
			state: checkOK, detail: "networks: a, b", networks: []string{"a", "b"},
		},
		{
			name: "network missing", yaml: "networks: [a, b]\n",
			setup: func(f *fakeDocker) { f.Networks = map[string]bool{"a": true} },
			state: checkFail, detail: netNetworkMissingHint, networks: []string{"a", "b"},
		},
		{
			name: "invalid yaml", yaml: "network_mode: host\nnetworks: [a]\n",
			state: checkFail, detail: "cannot check — .makeslop.yaml not loaded (see secret scan)",
		},
	}
	for _, tc := range tests {
		for _, jsonMode := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/json=%v", tc.name, jsonMode), func(t *testing.T) {
				setHomeToTestParent(t)
				baseDir := t.TempDir()
				pwd := t.TempDir()
				t.Chdir(pwd)
				initWithImage(t, baseDir)
				if tc.yaml != "" {
					path := filepath.Join(evalSymlinks(t, pwd), projectconfig.Filename)
					if err := os.WriteFile(path, []byte(tc.yaml), 0o644); err != nil {
						t.Fatalf("write yaml: %v", err)
					}
				}
				fc := newFakeDocker(0, false)
				if tc.setup != nil {
					tc.setup(fc)
				}

				var err error
				if jsonMode {
					var check statusCheck
					var result statusResult
					check, result, err = statusJSONCheck(t, baseDir, depsFrom(fc), "network")
					if check.State != tc.state || check.Detail != tc.detail {
						t.Errorf("network check = %+v, want %s %q", check, tc.state, tc.detail)
					}
					if result.Ready != (tc.state != checkFail) {
						t.Errorf("ready = %v, want %v", result.Ready, tc.state != checkFail)
					}
				} else {
					var stderr string
					_, stderr, err = runCmdWithDeps(t, baseDir, depsFrom(fc), "status")
					glyph := statusGlyphs[tc.state].plain
					var line string
					for l := range strings.SplitSeq(stderr, "\n") {
						if f := strings.Fields(l); len(f) >= 2 && f[1] == "network" {
							line = l
							break
						}
					}
					if !strings.Contains(line, glyph) || !strings.HasSuffix(line, tc.detail) {
						t.Errorf("network line = %q, want glyph %q and detail %q; stderr=%q", line, glyph, tc.detail, stderr)
					}
					if tc.state == checkFail && !strings.Contains(stderr, "not ready — "+tc.detail) {
						t.Errorf("verdict must name the network hint: %q", stderr)
					}
				}
				if tc.state == checkFail {
					if !errors.Is(err, errSilent) {
						t.Errorf("failing network row must exit non-zero (errSilent); got %v", err)
					}
				} else if err != nil {
					t.Errorf("status should be ready; err=%v", err)
				}
				if !slices.Equal(fc.ContainersInspected, tc.containers) {
					t.Errorf("ContainersInspected = %v, want %v", fc.ContainersInspected, tc.containers)
				}
				if !slices.Equal(fc.NetworksInspected, tc.networks) {
					t.Errorf("NetworksInspected = %v, want %v", fc.NetworksInspected, tc.networks)
				}
			})
		}
	}
}

// Daemon down: inspected targets cannot be checked; built-in modes still ✓.
func TestStatus_NetworkRow_DaemonDown(t *testing.T) {
	tests := []struct {
		yaml   string
		state  checkState
		detail string
	}{
		{"network_mode: \"container:proxy\"\n", checkFail, "cannot check — daemon unreachable"},
		{"networks: [a]\n", checkFail, "cannot check — daemon unreachable"},
		{"network_mode: host\n", checkOK, "host"},
	}
	for _, tc := range tests {
		t.Run(tc.yaml, func(t *testing.T) {
			setHomeToTestParent(t)
			baseDir := t.TempDir()
			pwd := t.TempDir()
			t.Chdir(pwd)
			initWithImage(t, baseDir)
			path := filepath.Join(evalSymlinks(t, pwd), projectconfig.Filename)
			if err := os.WriteFile(path, []byte(tc.yaml), 0o644); err != nil {
				t.Fatalf("write yaml: %v", err)
			}
			fc := newFakeDocker(0, false)
			fc.PingErr = errors.New("connection refused")
			check, result, err := statusJSONCheck(t, baseDir, depsFrom(fc), "network")
			if check.State != tc.state || check.Detail != tc.detail {
				t.Errorf("network check = %+v, want %s %q", check, tc.state, tc.detail)
			}
			// The daemon row itself fails, so status is never ready here.
			assertNotReady(t, result, err)
			if len(fc.ContainersInspected)+len(fc.NetworksInspected) != 0 {
				t.Errorf("no inspect calls expected with daemon down; got %v %v", fc.ContainersInspected, fc.NetworksInspected)
			}
		})
	}
}

// Workspace unresolved → network row is info, like the secret scan.
func TestStatus_NetworkRow_WorkspaceUnresolved(t *testing.T) {
	setHomeToTestParent(t)
	baseDir := t.TempDir()
	t.Chdir(t.TempDir())
	if _, stderr, err := runCmd(t, baseDir, "init"); err != nil {
		t.Fatalf("init failed: %v; stderr=%q", err, stderr)
	}
	t.Chdir(t.TempDir()) // an unregistered directory
	check, result, err := statusJSONCheck(t, baseDir, newFakeStatusDeps(false, false), "network")
	if check.State != checkInfo || check.Detail != "" {
		t.Errorf("network check = %+v, want info", check)
	}
	// The workspace row fails, so status is not ready.
	assertNotReady(t, result, err)
}
