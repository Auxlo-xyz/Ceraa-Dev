package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// digest is hex(sha256(data)), the form SHA256SUMS is written in.
func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// releaseLine is one row of SHA256SUMS, including the two spaces sha256sum
// writes between the digest and the name.
func releaseLine(name string, data []byte) string {
	return digest(data) + "  " + name + "\n"
}

// TestCompareOrdersVersions is the ordering the whole feature rests on: get it
// backwards and a working install is told to downgrade.
func TestCompareOrdersVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.4.6", "0.5.0", -1},
		{"0.5.0", "0.4.6", 1},
		{"0.5.0", "v0.5.0", 0},
		{"0.4.6-dev", "0.4.6", -1},
		{"0.4.6-dev", "v0.5.0", -1},
		{"v0.5.0", "0.4.6-dev", 1},
		// Numeric, not lexicographic: 0.10.0 is after 0.9.0.
		{"0.10.0", "0.9.0", 1},
		{"0.9.0", "0.10.0", -1},
		{"0.5.0", "0.5.0", 0},
		// A release sorts after its own release candidate.
		{"1.0.0", "1.0.0-rc.1", 1},
		{"1.0.0-rc.1", "1.0.0", -1},
		{"1.0.0-rc.1", "1.0.0-rc.2", -1},
		// Missing parts compare as zero rather than as a shorter version.
		{"1.0", "1.0.0", 0},
		// Build metadata never affects the order, even when it contains a
		// hyphen that would otherwise read as a prerelease.
		{"0.9.2+workbuddy-polish", "v0.9.2", 0},
		{"0.9.2+build.7", "0.9.2", 0},
		{"1.0.0-alpha+sha.123", "1.0.0-alpha", 0},
		{"1.0.0-alpha+sha.123", "1.0.0", -1},
	}
	for _, tc := range cases {
		if got := Compare(tc.a, tc.b); got != tc.want {
			t.Errorf("Compare(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

// An unparseable version sorts last, so it is treated as current rather than as
// something to move away from. Guessing the other way would tell somebody to
// downgrade off a string nobody understands.
func TestCompareTreatsAnUnknownVersionAsNewest(t *testing.T) {
	if got := Compare("", "0.1.0"); got <= 0 {
		t.Errorf("Compare(\"\", \"0.1.0\") = %d, want a value above 0", got)
	}
	if got := Compare("garbage", "0.1.0"); got <= 0 {
		t.Errorf("Compare(\"garbage\", \"0.1.0\") = %d, want a value above 0", got)
	}
	if got := Compare("", "garbage"); got != 0 {
		t.Errorf("Compare(\"\", \"garbage\") = %d, want 0 (neither parses)", got)
	}
}

// The shape a development build reports is the one a developer actually runs,
// so it has to see its own release as an update.
func TestNewerSeesADevBuildAsBehind(t *testing.T) {
	cases := []struct {
		current, latest string
		want            bool
	}{
		{"0.4.6-dev", "v0.5.0", true},
		{"0.4.6", "v0.5.0", true},
		{"0.5.0-dev", "v0.5.0", true},
		{"0.5.0", "v0.5.0", false},
		{"0.5.1", "v0.5.0", false},
		{"0.9.2+workbuddy-polish", "v0.9.2", false},
		{"0.0.0-dev", "v0.5.0", true},
	}
	for _, tc := range cases {
		if got := Newer(tc.current, tc.latest); got != tc.want {
			t.Errorf("Newer(%q, %q) = %v, want %v", tc.current, tc.latest, got, tc.want)
		}
	}
}

// The filename is matched exactly and never by prefix. install.sh anchors the
// same match for the same reason: a line for a different file must not be able
// to stand in for this one, or a substituted asset would pass its own check.
func TestChecksumForMatchesTheNameExactly(t *testing.T) {
	decoy := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	real := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	// Decoy first on purpose: a prefix match would return it.
	sums := []byte(decoy + "  ceraa-linux-amd64-notreally\n" + real + "  ceraa-linux-amd64\n")

	got, err := checksumFor(sums, "ceraa-linux-amd64")
	if err != nil {
		t.Fatalf("checksumFor: %v", err)
	}
	if got != real {
		t.Errorf("checksumFor returned %s, want the digest for the exact name %s", got, real)
	}
}

// sha256sum writes a leading "*" when asked for a binary-mode checksum, and a
// release can be produced either way.
func TestChecksumForAcceptsTheBinaryModeMarker(t *testing.T) {
	want := "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	got, err := checksumFor([]byte(want+"  *ceraa-linux-amd64\n"), "ceraa-linux-amd64")
	if err != nil {
		t.Fatalf("checksumFor: %v", err)
	}
	if got != want {
		t.Errorf("checksumFor = %s, want %s", got, want)
	}
}

func TestChecksumForRejectsWhatIsNotPublished(t *testing.T) {
	sums := []byte("dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd  ceraa-linux-amd64\n")
	if _, err := checksumFor(sums, "system.txt"); err == nil {
		t.Error("a name that is not in SHA256SUMS was accepted")
	}
	// A digest of the wrong length is not something to trust with an executable.
	bad := []byte("dead  ceraa-linux-amd64\n")
	if _, err := checksumFor(bad, "ceraa-linux-amd64"); err == nil {
		t.Error("a digest that is not a sha256 was accepted")
	}
}

// The tag is concatenated into a URL, so what it may contain is not a style
// question.
func TestNormalizeTagOnlyAcceptsAVersion(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"v0.5.0", "v0.5.0", false},
		{"0.5.0", "v0.5.0", false},
		{" v0.5.0 ", "v0.5.0", false},
		{"v0.5.0-rc.1", "v0.5.0-rc.1", false},
		{"", "", true},
		{"latest", "", true},
		{"v0.5", "", true},
		{"v0.5.0/../../etc/passwd", "", true},
		{"v0.5.0%2f..", "", true},
		{"http://evil.example/v0.5.0", "", true},
	}
	for _, tc := range cases {
		got, err := normalizeTag(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("normalizeTag(%q) = %q, want an error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("normalizeTag(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("normalizeTag(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// The loader no longer reads disk prompt files because the prompt is embedded.
// Self-update therefore never needs a prompt target.

func TestAssetNameIsWhatTheReleasePublishes(t *testing.T) {
	name, err := assetName()
	if err != nil {
		t.Fatalf("assetName on this platform: %v", err)
	}
	// The release workflow publishes exactly these four names, so anything else
	// would be a file nobody ever uploaded.
	valid := map[string]bool{
		"ceraa-linux-amd64":  true,
		"ceraa-linux-arm64":  true,
		"ceraa-darwin-amd64": true,
		"ceraa-darwin-arm64": true,
	}
	if !valid[name] {
		t.Errorf("assetName = %q, which is not one of the published release assets", name)
	}
}

// A downloaded file that has to run before anything is replaced means the
// probe itself must work on a plain file, not only on a Go binary. This is a
// shell script standing in for the release.
func TestProbeReadsTheFirstLineOfStdout(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ceraa")
	script := "#!/bin/sh\n# a warning would go to stderr\necho 'ceraa 0.5.0'\necho extra\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := probe(context.Background(), path)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if got != "ceraa 0.5.0" {
		t.Errorf("probe = %q, want %q", got, "ceraa 0.5.0")
	}
}

// stubRelease points the package at a local server standing in for
// EmperorMK/Ceraa-Dev GitHub releases: releases/latest redirects to the
// tag, and assets live at releases/download/<tag>/<name>, exactly the
// predictable URLs the real mechanism fetches. A name absent from files
// answers 404, the way a release without that asset does.
//
// githubBaseURL is a package var precisely so this is possible: nothing
// here talks to GitHub in a unit test, and nothing here can be configured
// by a user either.
func stubRelease(t *testing.T, tag string, files map[string][]byte) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/"+Repo+"/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/"+Repo+"/releases/tag/"+tag)
		w.WriteHeader(http.StatusFound)
	})
	prefix := "/" + Repo + "/releases/download/" + tag + "/"
	mux.HandleFunc(prefix, func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, prefix)
		data, ok := files[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write(data)
	})
	srv := httptest.NewServer(mux)
	old := githubBaseURL
	githubBaseURL = srv.URL
	t.Cleanup(func() {
		githubBaseURL = old
		srv.Close()
	})
	return srv
}

// Latest reads the tag out of the releases/latest redirect target; no
// release document and no API call are involved.
func TestLatestReadsTheTagFromTheRedirect(t *testing.T) {
	stubRelease(t, "v0.5.0", nil)
	tag, err := Latest(context.Background())
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if tag != "v0.5.0" {
		t.Errorf("Latest = %q, want v0.5.0", tag)
	}
}

// A redirect off the GitHub asset hosts cannot name the version the
// updater then fetches.
func TestLatestRefusesAnOffAllowlistRedirect(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/"+Repo+"/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://attacker.example/releases/tag/v9.9.9")
		w.WriteHeader(http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	old := githubBaseURL
	githubBaseURL = srv.URL
	defer func() { githubBaseURL = old }()

	if tag, err := Latest(context.Background()); err == nil {
		t.Fatalf("Latest accepted an off-allowlist redirect and returned %q", tag)
	}
}

// The release home is pinned: Ceraa Dev releases exist only on
// EmperorMK/Ceraa-Dev GitHub releases, and every update URL is built
// from that one repo.
func TestReleaseHomeIsEmperorMKCeraaDev(t *testing.T) {
	if Repo != "EmperorMK/Ceraa-Dev" {
		t.Fatalf("Repo = %q, want EmperorMK/Ceraa-Dev", Repo)
	}
	if got, want := latestReleaseURL(), "https://github.com/EmperorMK/Ceraa-Dev/releases/latest"; got != want {
		t.Errorf("latestReleaseURL = %q, want %q", got, want)
	}
	if got, want := releaseAssetURL("v1.5.0", "ceraa-linux-amd64"),
		"https://github.com/EmperorMK/Ceraa-Dev/releases/download/v1.5.0/ceraa-linux-amd64"; got != want {
		t.Errorf("releaseAssetURL = %q, want %q", got, want)
	}
}

// No update or install path may point at the old GitLab/Auxlo homes.
// This is the pin that keeps a future edit from quietly re-adding a
// mirror fallback the release policy forbids.
func TestUpdatePathsCarryNoGitLabOrAuxloHome(t *testing.T) {
	for _, path := range []string{
		"selfupdate.go",
		"../../install.sh",
		"../../scripts/selfupdate.sh",
		"../../scripts/release-fast.sh",
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for _, banned := range []string{
			"gitlab.com/auxloxyz",
			"auxloxyz%2Fceraa",
			"gl.auxlo.xyz",
			"ceraa.auxlo.xyz",
			"storage.googleapis.com",
		} {
			if strings.Contains(string(data), banned) {
				t.Errorf("%s still references %s", path, banned)
			}
		}
	}
}

// A tag asked for by name is fetched from that tag's own release assets,
// not from the newest release.
func TestApplyFollowsAnExplicitTag(t *testing.T) {
	stubTarget(t)
	asset, _ := assetName()
	updated := []byte("#!/bin/sh\necho 'ceraa 0.5.0'\n")
	stubRelease(t, "v0.5.0", map[string][]byte{
		asset:        updated,
		"SHA256SUMS": []byte(releaseLine(asset, updated)),
	})

	result, err := Apply(context.Background(), "v0.5.0")
	if err != nil {
		t.Fatalf("Apply with an explicit tag: %v", err)
	}
	if result.Tag != "v0.5.0" || !result.Replaced {
		t.Errorf("Tag = %q, Replaced = %v", result.Tag, result.Replaced)
	}
}

// stubTarget installs a scratch file as the thing that gets replaced. Without
// this the update would replace the test binary itself, and the test would never
// get to report anything.
func stubTarget(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ceraa")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho 'ceraa 0.4.6'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := targetBinary
	targetBinary = func() (string, error) { return path, nil }
	t.Cleanup(func() { targetBinary = old })
	return dir, path
}

func TestApplyReplacesTheBinary(t *testing.T) {
	dir, target := stubTarget(t)

	asset, _ := assetName()
	updated := []byte("#!/bin/sh\necho 'ceraa 0.5.0'\n")
	sums := []byte(releaseLine(asset, updated))
	stubRelease(t, "v0.5.0", map[string][]byte{
		asset:        updated,
		"SHA256SUMS": sums,
	})

	result, err := Apply(context.Background(), "")
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !result.Replaced {
		t.Error("Apply reported no replacement")
	}
	if result.Tag != "v0.5.0" {
		t.Errorf("Tag = %q, want v0.5.0", result.Tag)
	}
	if result.Probed != "ceraa 0.5.0" {
		t.Errorf("Probed = %q, want %q", result.Probed, "ceraa 0.5.0")
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read the replaced binary: %v", err)
	}
	if string(got) != string(updated) {
		t.Errorf("the binary was not replaced with the release bytes")
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Errorf("the replaced binary is not executable: %v", info.Mode())
	}

	// Prompt is embedded in the replacement binary, so no sidecar is written.
	if _, err := os.Stat(filepath.Join(dir, "prompt", "system.txt")); err == nil {
		t.Error("a prompt sidecar was written for an embedded prompt")
	}
	// The staged candidate must not be left behind next to the binary.
	leftovers, err := filepath.Glob(filepath.Join(dir, ".ceraa-update-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) > 0 {
		t.Errorf("staged files were left behind: %v", leftovers)
	}
}

// The probe is the last gate before a rename that cannot be undone by this
// process. A candidate that starts but is not the release the tag names must
// cost the whole update.
func TestApplyLeavesTheInstallAloneWhenTheCandidateIsNotTheRelease(t *testing.T) {
	_, target := stubTarget(t)
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}

	asset, _ := assetName()
	// Runs, and reports a version the tag does not name.
	wrong := []byte("#!/bin/sh\necho 'ceraa 9.9.9'\n")
	stubRelease(t, "v0.5.0", map[string][]byte{
		asset:        wrong,
		"SHA256SUMS": []byte(releaseLine(asset, wrong)),
	})

	if _, err := Apply(context.Background(), ""); err == nil {
		t.Fatal("Apply accepted a candidate that reports the wrong version")
	} else if !strings.Contains(err.Error(), "nothing was replaced") {
		t.Errorf("error does not say the install was left alone: %v", err)
	}

	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Error("the installed binary changed even though the update was refused")
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(target), ".ceraa-update-*"))
	if len(leftovers) > 0 {
		t.Errorf("a refused update left staged files behind: %v", leftovers)
	}
}

// A checksum mismatch is a corrupt or substituted download, and it has to be
// caught before the bytes are made executable anywhere.
func TestApplyRefusesAChecksumMismatch(t *testing.T) {
	_, target := stubTarget(t)
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}

	asset, _ := assetName()
	payload := []byte("#!/bin/sh\necho 'ceraa 0.5.0'\n")
	sums := []byte(digest([]byte("something else")) + "  " + asset + "\n")
	stubRelease(t, "v0.5.0", map[string][]byte{
		asset:        payload,
		"SHA256SUMS": sums,
	})

	if _, err := Apply(context.Background(), ""); err == nil {
		t.Fatal("Apply accepted a checksum mismatch")
	} else if !strings.Contains(err.Error(), "checksum mismatch") {
		t.Errorf("error does not name the mismatch: %v", err)
	}

	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Error("the installed binary changed despite a checksum mismatch")
	}
}

// A tag that is not a version never reaches the network.
func TestApplyRejectsATagThatIsNotAVersion(t *testing.T) {
	_, target := stubTarget(t)
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(context.Background(), "../../etc/passwd"); err == nil {
		t.Fatal("Apply accepted a tag that is not a version")
	}
	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Error("the installed binary changed")
	}
}

// A release no longer carries a prompt sidecar; the binary is self-contained.
func TestApplyDoesNotCreatePromptSidecar(t *testing.T) {
	_, target := stubTarget(t)
	asset, _ := assetName()
	updated := []byte("#!/bin/sh\necho 'ceraa 0.5.0'\n")
	stubRelease(t, "v0.5.0", map[string][]byte{
		asset:        updated,
		"SHA256SUMS": []byte(releaseLine(asset, updated)),
	})

	if _, err := Apply(context.Background(), ""); err != nil {
		t.Fatalf("Apply without a prompt: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(target), "prompt", "system.txt")); err == nil {
		t.Error("a prompt sidecar was written for an embedded prompt release")
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("the binary was not replaced: %v", err)
	}
}

func TestStatusSaysWhatMatters(t *testing.T) {
	current := Status{Current: "0.4.6", Latest: "v0.5.0", Available: true}
	if got := current.String(); !strings.Contains(got, "0.4.6 -> v0.5.0") {
		t.Errorf("available status = %q", got)
	}
	quiet := Status{Current: "0.5.0", Latest: "v0.5.0"}
	if got := quiet.String(); !strings.Contains(got, "current") {
		t.Errorf("current status = %q", got)
	}
}

// The GitHub release shape is the flat binary plus its .upx variant; there
// is no .gz asset to fall back to, and the updater must not invent one. A
// release whose SHA256SUMS lists only a .gz name is refused before any
// download, with the install untouched.
func TestApplyDoesNotInventAGzippedAsset(t *testing.T) {
	_, target := stubTarget(t)
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	asset, _ := assetName()
	updated := []byte("#!/bin/sh\necho 'ceraa 0.6.0'\n")
	stubRelease(t, "v0.6.0", map[string][]byte{
		asset + ".gz": updated,
		"SHA256SUMS":  []byte(releaseLine(asset+".gz", updated)),
	})

	if _, err := Apply(context.Background(), ""); err == nil {
		t.Fatal("Apply accepted a release with no flat binary asset")
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(before) {
		t.Error("the installed binary changed")
	}
}

// A release that publishes the cdylib as a release asset: the update brings
// the library along beside the binary, verified against the same
// SHA256SUMS as the binary.
func TestApplyBringsTheFazeCdylibAlong(t *testing.T) {
	dir, _ := stubTarget(t)
	asset, _ := assetName()
	updated := []byte("#!/bin/sh\necho 'ceraa 0.5.0'\n")
	lib := []byte("fake cdylib bytes")
	stubRelease(t, "v0.5.0", map[string][]byte{
		asset:        updated,
		libAssetName: lib,
		"SHA256SUMS": []byte(releaseLine(asset, updated) + releaseLine(libAssetName, lib)),
	})

	result, err := Apply(context.Background(), "")
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !result.Replaced || result.Note == "" {
		t.Fatalf("Replaced=%v Note=%q, want replaced with the cdylib noted", result.Replaced, result.Note)
	}
	got, err := os.ReadFile(filepath.Join(dir, libAssetName))
	if err != nil {
		t.Fatalf("the cdylib did not land beside the binary: %v", err)
	}
	if string(got) != string(lib) {
		t.Error("the cdylib bytes do not match the release asset")
	}
	info, err := os.Stat(filepath.Join(dir, libAssetName))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644", info.Mode())
	}
	leftovers, _ := filepath.Glob(filepath.Join(dir, ".ceraa-update-*"))
	if len(leftovers) > 0 {
		t.Errorf("staged files were left behind: %v", leftovers)
	}
}

// A static-era release carries no library asset and its binary runs without
// one: the leg skips and the update reads exactly as it did before. The
// same skip covers a SHA256SUMS that lists the library while the asset
// itself answers 404.
func TestApplySkipsTheCdylibOnAStaticEraRelease(t *testing.T) {
	for _, listed := range []bool{false, true} {
		dir, _ := stubTarget(t)
		asset, _ := assetName()
		updated := []byte("#!/bin/sh\necho 'ceraa 0.5.0'\n")
		sums := releaseLine(asset, updated)
		if listed {
			sums += releaseLine(libAssetName, []byte("fake cdylib bytes"))
		}
		stubRelease(t, "v0.5.0", map[string][]byte{
			asset:        updated,
			"SHA256SUMS": []byte(sums),
		})

		result, err := Apply(context.Background(), "")
		if err != nil {
			t.Fatalf("Apply (listed=%v): %v", listed, err)
		}
		if !result.Replaced || result.Note != "" {
			t.Fatalf("listed=%v Replaced=%v Note=%q, want replaced with an empty note", listed, result.Replaced, result.Note)
		}
		if _, err := os.Stat(filepath.Join(dir, libAssetName)); !os.IsNotExist(err) {
			t.Errorf("listed=%v: a cdylib was written for a release that ships none", listed)
		}
	}
}

// The cdylib is a checksum-gated part of the install like the binary: bytes
// that do not match the release's published digest cost the whole update.
func TestApplyRefusesToUpdateWhenTheCdylibFailsVerification(t *testing.T) {
	_, target := stubTarget(t)
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	asset, _ := assetName()
	updated := []byte("#!/bin/sh\necho 'ceraa 0.5.0'\n")
	lib := []byte("tampered cdylib bytes")
	stubRelease(t, "v0.5.0", map[string][]byte{
		asset:        updated,
		libAssetName: []byte("not the digest"),
		"SHA256SUMS": []byte(releaseLine(asset, updated) + releaseLine(libAssetName, lib)),
	})

	if _, err := Apply(context.Background(), ""); err == nil {
		t.Fatal("Apply accepted a cdylib that fails verification")
	}
	got, _ := os.ReadFile(target)
	if string(got) != string(before) {
		t.Error("the install was touched by a failed cdylib leg")
	}
}

// Same-source checksums mean the host choice is the trust choice: only
// github.com and its release asset storage may serve update bytes. The
// old GitLab hosts are refused like any other stranger.
func TestAssetHostAllowlist(t *testing.T) {
	for _, raw := range []string{
		"https://github.com/EmperorMK/Ceraa-Dev/releases/latest",
		"https://github.com/EmperorMK/Ceraa-Dev/releases/download/v1.5.0/ceraa-linux-amd64",
		"https://release-assets.githubusercontent.com/github-production-release-asset/1/abc?sig=x",
		"http://127.0.0.1:8080/asset",
	} {
		if !assetHostAllowed(raw) {
			t.Errorf("%s refused", raw)
		}
	}
	for _, raw := range []string{
		"https://attacker.example/ceraa-linux-amd64",
		"https://github.com.attacker.example/x",
		"https://gitlab.com/auxloxyz/ceraa/-/releases",
		"https://storage.googleapis.com/gitlab-objects/x",
		"https://objects.githubusercontent.com/x",
		"http://github.com/x",
		"https://user:pass@github.com/x",
	} {
		if assetHostAllowed(raw) {
			t.Errorf("%s allowed", raw)
		}
	}
}

func TestProbeEnvIsScrubbed(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "bot-token-value")
	for _, entry := range probeEnv() {
		if strings.Contains(entry, "bot-token-value") {
			t.Fatalf("probe env carries a credential: %s", entry)
		}
	}
}
