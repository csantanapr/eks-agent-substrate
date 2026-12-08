package credprovideraws

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"github.com/csantanapr/eks-agent-substrate/native/installer/internal/plugin"
)

func none(string) (string, bool) { return "", false }

func withTag(tag string) func(string) (string, bool) {
	return func(k string) (string, bool) { return tag, k == "CREDPROVIDER_TAG" }
}

// failPin stands in for the registry, failing the test if it is asked.
func failPin(t *testing.T) {
	t.Helper()
	prev := pinRelease
	t.Cleanup(func() { pinRelease = prev })
	pinRelease = func(_ context.Context, tagged string) (string, error) {
		t.Errorf("the registry was asked for %s", tagged)
		return "", errors.New("asked")
	}
}

// The default (CREDPROVIDER_TAG empty or the default tag) is the pinned
// release image and commit, and makes no registry call.
func TestProviderReleaseDefaultIsPinned(t *testing.T) {
	failPin(t)
	want := "ghcr.io/csantanapr/credprovider-aws-secrets-manager/asm-credential-provider:v0.1.1@sha256:4d033f68d94e4b07d05a00c605519fab9987e006db035a2b64b1a96bf6dea9e2"
	for _, lookup := range []func(string) (string, bool){none, withTag(""), withTag("v0.1.1")} {
		r, err := providerRelease(context.Background(), lookup)
		if err != nil || r.image != want || r.tag != "v0.1.1" || r.commit != "a7f156448f3ba426ecf3388644b49d2dba227a7d" {
			t.Errorf("release = %+v, %v", r, err)
		}
	}
	if !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(Digest) || !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(Commit) {
		t.Errorf("the default pin is malformed: %s %s", Digest, Commit)
	}
}

// Both ways for another tag: a published one is resolved to a digest and has
// no pinned commit; a malformed one never reaches the registry; one with no
// image, or an unreachable registry, is refused naming CREDPROVIDER_TAG and
// not the value.
func TestProviderReleaseOtherTag(t *testing.T) {
	prev := pinRelease
	t.Cleanup(func() { pinRelease = prev })
	pinRelease = func(_ context.Context, tagged string) (string, error) { return tagged + "@sha256:aa", nil }
	r, err := providerRelease(context.Background(), withTag("v0.2.0"))
	if err != nil || r.image != ProviderRepo+":v0.2.0@sha256:aa" || r.tag != "v0.2.0" || r.commit != "" {
		t.Errorf("release = %+v, %v", r, err)
	}
	failPin(t)
	if _, err := providerRelease(context.Background(), withTag("not a tag")); err == nil || !strings.Contains(err.Error(), "CREDPROVIDER_TAG") || strings.Contains(err.Error(), "not a tag") {
		t.Errorf("malformed tag: %v", err)
	}
	t.Cleanup(func() { pinRelease = prev })
	for code, want := range map[int]string{http.StatusNotFound: "names no published", http.StatusServiceUnavailable: "could not resolve"} {
		pinRelease = func(_ context.Context, _ string) (string, error) { return "", &transport.Error{StatusCode: code} }
		_, err := providerRelease(context.Background(), withTag("v9.9.9"))
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "CREDPROVIDER_TAG") || strings.Contains(err.Error(), "v9.9.9") {
			t.Errorf("status %d: %v", code, err)
		}
	}
}

// Check refuses an unknown tag, and Deploy refuses it before any AWS or
// kubectl call (no credential lookup, no child process).
func TestUnknownTagIsRefusedBeforeAWSAndKubectl(t *testing.T) {
	prevPin, prevCaller, prevExec := pinRelease, caller, plugin.Exec
	t.Cleanup(func() { pinRelease, caller, plugin.Exec = prevPin, prevCaller, prevExec })
	pinRelease = func(_ context.Context, _ string) (string, error) {
		return "", &transport.Error{StatusCode: http.StatusNotFound}
	}
	calls := 0
	caller = func(context.Context, plugin.Options) (aws.Config, string, string, error) {
		calls++
		return aws.Config{}, "", "", nil
	}
	plugin.Exec = func(context.Context, io.Writer, plugin.Cmd) error { calls++; return nil }
	if err := checkSettings(withTag("v9.9.9")); err == nil {
		t.Error("Check accepted an unknown tag")
	}
	t.Setenv("CREDPROVIDER_TAG", "v9.9.9")
	err := Deploy(context.Background(), io.Discard, plugin.Options{TreeRoot: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "CREDPROVIDER_TAG") || calls != 0 {
		t.Errorf("Deploy: %v after %d AWS or child calls", err, calls)
	}
}

// The Deployment that is applied runs the release image, pinned by digest.
func TestProviderManifestRunsTheReleaseImage(t *testing.T) {
	failPin(t)
	r, err := providerRelease(context.Background(), none)
	if err != nil {
		t.Fatal(err)
	}
	out, err := providerManifest([]byte(providerBase), r.image, "abc")
	if err != nil {
		t.Fatal(err)
	}
	if want := "image: " + ProviderRepo + ":" + Tag + "@" + Digest + "\n"; !strings.Contains(string(out), want) || strings.Contains(string(out), "ko://") {
		t.Errorf("manifest lacks %q or keeps ko://:\n%s", want, out)
	}
}

// Both ways: the source is a shallow fetch of the release's tag, and a tag
// that is not at the pinned commit is refused.
func TestFetchSourceFetchesTheTagAndChecksTheCommit(t *testing.T) {
	prev := plugin.Exec
	t.Cleanup(func() { plugin.Exec = prev })
	head := Commit
	var argvs []string
	plugin.Exec = func(_ context.Context, _ io.Writer, c plugin.Cmd) error {
		argvs = append(argvs, strings.Join(c.Argv, " "))
		if c.Stdout != nil {
			io.WriteString(c.Stdout, head+"\n")
		}
		return nil
	}
	dir := filepath.Join(t.TempDir(), "src")
	if err := fetchSource(context.Background(), io.Discard, dir, Tag, Commit); err != nil {
		t.Fatal(err)
	}
	if want := "git fetch --quiet --depth 1 " + SourceRepo + " refs/tags/" + Tag; !strings.Contains(strings.Join(argvs, "\n"), want) {
		t.Errorf("argvs = %q, want %q", argvs, want)
	}
	if _, err := os.Stat(filepath.Join(dir, completeMarker)); err != nil {
		t.Error(err)
	}
	head = "0000000000000000000000000000000000000000"
	if err := fetchSource(context.Background(), io.Discard, filepath.Join(t.TempDir(), "src"), Tag, Commit); err == nil {
		t.Error("a tag at another commit was accepted")
	}
	if err := fetchSource(context.Background(), io.Discard, filepath.Join(t.TempDir(), "src"), "v0.2.0", ""); err != nil {
		t.Errorf("a non-default tag has no pinned commit: %v", err)
	}
}
