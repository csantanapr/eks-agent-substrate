package controlplane

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	"github.com/csantanapr/eks-agent-substrate/native/installer/internal/awsx"
	"github.com/csantanapr/eks-agent-substrate/native/installer/internal/plugin"
	"github.com/csantanapr/eks-agent-substrate/native/installer/internal/probe"
)

// fakeDigest is the overlay digest the seam gives in these tests.
const fakeDigest = "0123456789abcdef"

// treeOf is the tree Deploy and Delete use for release r on o's cluster,
// with the fake overlay digest.
func treeOf(o Options, r plugin.Release) string {
	return r.Locate(o.TreeRoot, fakeDigest, o.Region).Tree
}

// cacheTree makes tree a finished fetch of ref, which FetchTree reuses.
func cacheTree(t *testing.T, tree, ref string) {
	t.Helper()
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, completeMarker), []byte(ref+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

type deleteCall struct {
	dir  string
	env  []string
	argv []string
}

// deleteEnv gives Delete a cached tree, a private cache dir for the
// kubeconfig, a stub cluster read and a recording runner.
func deleteEnv(t *testing.T, describeErr error, runErr func(argv []string) error) (o Options, calls *[]deleteCall, kc string) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	o = opts()
	o.TreeRoot = t.TempDir()
	cacheTree(t, treeOf(o, plugin.Needs{}.Release(o.Tag, o.ImageRepo)), o.Tag)
	kc = awsx.KubeconfigPath(o.Cluster, o.Region)
	prevDescribe, prevRun := describeCluster, deleteRun
	prevRead, prevRemove, prevOverlay, prevInstalled, prevDigest := loadRecord, removePlugins, applyOverlay, readInstalled, overlayDigest
	t.Cleanup(func() {
		describeCluster, deleteRun = prevDescribe, prevRun
		loadRecord, removePlugins, applyOverlay, readInstalled, overlayDigest = prevRead, prevRemove, prevOverlay, prevInstalled, prevDigest
	})
	overlayDigest = func(string) (string, error) { return fakeDigest, nil }
	loadRecord = func(context.Context, io.Writer, plugin.Options) (plugin.Record, error) { return plugin.Record{}, nil }
	readInstalled = func(context.Context, string) (probe.Result, error) {
		return probe.Result{Installed: true, Atelet: true, Version: o.Tag}, nil
	}
	removePlugins = func(_ context.Context, _ io.Writer, action string, ids []string, _ plugin.Options) error {
		*calls = append(*calls, deleteCall{argv: append([]string{"plugins", action}, ids...)})
		return nil
	}
	applyOverlay = func(io.Writer, string, string, string) error { return nil }
	describeCluster = func(context.Context, string, string, string) (awsx.Cluster, error) {
		if describeErr != nil {
			return awsx.Cluster{}, describeErr
		}
		return awsx.Cluster{Name: "demo", Status: "ACTIVE", Endpoint: "https://example.invalid",
			CA: base64.StdEncoding.EncodeToString([]byte("ca"))}, nil
	}
	calls = &[]deleteCall{}
	deleteRun = func(_ context.Context, _ io.Writer, dir string, env []string, argv ...string) error {
		// The kubeconfig is written, private, before any child runs.
		if st, err := os.Stat(kc); err != nil || st.Mode().Perm() != 0o600 {
			return fmt.Errorf("kubeconfig not ready when %v ran: %v", argv, err)
		}
		*calls = append(*calls, deleteCall{dir, env, argv})
		if runErr != nil {
			return runErr(argv)
		}
		return nil
	}
	return o, calls, kc
}

func TestDeleteRunsAteSetupWaitsAndRemovesTheKubeconfig(t *testing.T) {
	o, calls, kc := deleteEnv(t, nil, nil)
	var out bytes.Buffer
	if err := Delete(context.Background(), &out, o); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 3 {
		t.Fatalf("want the plugin removal, ate-setup, then kubectl wait, got %v", *calls)
	}
	// Every recorded plugin is removed (no IDs: all of them) before ate-system.
	if want := []string{"plugins", plugin.ActionRemove}; !slices.Equal((*calls)[0].argv, want) {
		t.Errorf("first call = %v, want %v", (*calls)[0].argv, want)
	}
	del, wait := (*calls)[1], (*calls)[2]
	if want := []string{"go", "run", "./cmd/ate-setup", "delete", "ate-system", "--context", "demo"}; !slices.Equal(del.argv, want) {
		t.Errorf("delete argv = %v, want %v", del.argv, want)
	}
	if del.dir != treeOf(o, plugin.Needs{}.Release(o.Tag, o.ImageRepo)) {
		t.Errorf("ate-setup ran in %q, not the cached tree", del.dir)
	}
	for _, want := range []string{"KUBECONFIG=" + kc, "KUBECTL_CONTEXT=", "NO_DEV_ENV=1", "ATE_INSTALL_STORAGE_BACKEND=s3", "AWS_PROFILE=p"} {
		if !slices.Contains(del.env, want) {
			t.Errorf("ate-setup env lacks %s", want)
		}
	}
	if want := []string{"kubectl", "--context", "demo", "wait", "--for=delete", "namespace/ate-system", "--timeout=10m"}; !slices.Equal(wait.argv, want) {
		t.Errorf("wait argv = %v, want %v", wait.argv, want)
	}
	if !slices.Contains(wait.env, "KUBECONFIG="+kc) {
		t.Errorf("kubectl wait env lacks the installer's kubeconfig: %v", wait.env)
	}
	for _, c := range *calls {
		if c.argv[0] == "bash" || c.argv[0] == "sh" || slices.Contains(c.argv, "-c") {
			t.Errorf("a shell ran: %v", c.argv)
		}
	}
	if _, err := os.Stat(kc); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("kubeconfig %s is still there (%v)", kc, err)
	}
	if !strings.HasSuffix(strings.TrimSpace(out.String()), RemovedLine) {
		t.Errorf("output does not end with %q:\n%s", RemovedLine, out.String())
	}
}

// The lines the wizard's Remove Substrate checklist keys off come in the
// order the work runs: RemovePluginsLine before any plugin is removed, then
// the ate-setup command line (DeleteLine) only after the plugins are gone,
// then RemovedLine.
func TestDeletePrintsTheChecklistLinesInOrder(t *testing.T) {
	o, _, _ := deleteEnv(t, nil, nil)
	var seen string
	removePlugins = func(_ context.Context, w io.Writer, _ string, _ []string, _ plugin.Options) error {
		seen = w.(*bytes.Buffer).String()
		fmt.Fprintln(w, plugin.RemoveLine+"efs")
		return nil
	}
	var out bytes.Buffer
	if err := Delete(context.Background(), &out, o); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seen, RemovePluginsLine) || strings.Contains(seen, DeleteLine) {
		t.Errorf("when the plugins' removal started the output was:\n%s", seen)
	}
	got := out.String()
	at := func(s string) int { return strings.Index(got, s) }
	if !(at(RemovePluginsLine) >= 0 && at(RemovePluginsLine) < at(plugin.RemoveLine+"efs") &&
		at(plugin.RemoveLine+"efs") < at(DeleteLine+" --context demo") && at(DeleteLine) < at(RemovedLine)) {
		t.Errorf("lines out of order:\n%s", got)
	}
}

// A recorded plugin that needs Auto Mode (mode3-iso, the AWS Nitro sandbox
// class's) never stops the removal: Delete reads the cluster but not into
// Options.AutoMode, and the deploy's Auto Mode refusal must not reach it. It
// went live on sub-p15 as "plugin mode3-iso needs EKS Auto Mode" before the
// refusal moved out of resolvePlugins.
func TestDeleteRemovesARecordedAutoModePlugin(t *testing.T) {
	o, calls, _ := deleteEnv(t, nil, nil)
	loadRecord = func(context.Context, io.Writer, plugin.Options) (plugin.Record, error) {
		return plugin.Record{Plugins: []string{"cp-test-auto"}}, nil
	}
	if err := Delete(context.Background(), io.Discard, o); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 3 || (*calls)[0].argv[0] != "plugins" {
		t.Errorf("calls %v", *calls)
	}
}

// #22 (review R1 of #21), both ways: a record with a data key this
// installer does not know stops --remove-control-plane before the plugins'
// removal (which writes the record and would drop the key) and before
// ate-setup delete, naming the key; without it the removal runs.
func TestDeleteRefusesARecordWithUnknownKeys(t *testing.T) {
	for _, unknown := range [][]string{{"future-key"}, nil} {
		o, calls, _ := deleteEnv(t, nil, nil)
		loadRecord = func(context.Context, io.Writer, plugin.Options) (plugin.Record, error) {
			return plugin.Record{Plugins: []string{"cp-test-auto"}, Unknown: unknown}, nil
		}
		err := Delete(context.Background(), io.Discard, o)
		if unknown == nil {
			if err != nil || len(*calls) != 3 {
				t.Errorf("without the key: %v, calls %v", err, *calls)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "kube-system/substrate-eks-plugins holds data keys this installer does not know (future-key)") {
			t.Fatalf("want the refusal, got %v", err)
		}
		if len(*calls) != 0 {
			t.Errorf("ran after the refusal: %v", *calls)
		}
	}
}

// A failed delete keeps the kubeconfig for the retry and claims nothing.
func TestDeleteFailureStopsBeforeTheWait(t *testing.T) {
	o, calls, kc := deleteEnv(t, nil, func(argv []string) error {
		if argv[0] == "go" {
			return errors.New("exit status 1")
		}
		return nil
	})
	var out bytes.Buffer
	if err := Delete(context.Background(), &out, o); err == nil {
		t.Fatal("want the ate-setup error")
	}
	if len(*calls) != 2 {
		t.Errorf("want the plugin removal then the failed delete only, got %v", *calls)
	}
	if _, err := os.Stat(kc); err != nil {
		t.Errorf("kubeconfig removed after a failed delete: %v", err)
	}
	if strings.Contains(out.String(), RemovedLine) {
		t.Errorf("printed %q after a failure", RemovedLine)
	}
}

// Both directions: a cluster that is gone has nothing left to remove; a
// denied read is an error, never "gone".
func TestDeleteOfAClusterThatIsGone(t *testing.T) {
	gone := fmt.Errorf("describe demo: %w", &ekstypes.ResourceNotFoundException{Message: new(string)})
	o, calls, _ := deleteEnv(t, gone, nil)
	var out bytes.Buffer
	if err := Delete(context.Background(), &out, o); err != nil {
		t.Fatalf("gone cluster: %v", err)
	}
	if len(*calls) != 0 || !strings.Contains(out.String(), RemovedLine) {
		t.Errorf("gone cluster: calls %v, output %q", *calls, out.String())
	}

	o, calls, _ = deleteEnv(t, errors.New("describe demo: api error AccessDeniedException"), nil)
	out.Reset()
	if err := Delete(context.Background(), &out, o); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("denied read: want an error, got %v", err)
	}
	if len(*calls) != 0 || strings.Contains(out.String(), RemovedLine) {
		t.Errorf("denied read: calls %v, output %q", *calls, out.String())
	}
}

// With the Helm method, the releases go in reverse order of install, after
// the plugins and before ate-setup's delete.
func TestDeleteUninstallsTheHelmReleasesFirst(t *testing.T) {
	o, calls, _ := deleteEnv(t, nil, nil)
	o.Method, o.Charts = MethodHelm, t.TempDir()
	for _, p := range []string{"charts/substrate-crds/Chart.yaml", "charts/substrate-podcert/Chart.yaml",
		"charts/substrate-atelet/Chart.yaml", "charts/substrate/Chart.yaml", "hack/tools/helm/go.mod"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(o.Charts, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(o.Charts, p), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	prevHelm, prevRun := helmBinary, runCommand
	t.Cleanup(func() { helmBinary, runCommand = prevHelm, prevRun })
	helmBinary = func(context.Context, io.Writer, string) (string, error) { return "/bin/helm", nil }
	runCommand = func(_ context.Context, _ io.Writer, c command) error {
		*calls = append(*calls, deleteCall{c.Dir, c.Env, c.Argv})
		return nil
	}
	if err := Delete(context.Background(), io.Discard, o); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range *calls {
		switch {
		case c.argv[0] == "plugins":
			got = append(got, "plugins")
		case c.argv[0] == "/bin/helm":
			if c.argv[1] != "uninstall" || !slices.Contains(c.argv, "--ignore-not-found") {
				t.Errorf("helm %v", c.argv)
			}
			got = append(got, "uninstall "+c.argv[2])
		case slices.Contains(c.argv, "./cmd/ate-setup"):
			got = append(got, "ate-setup delete")
		case c.argv[0] == "kubectl":
			got = append(got, "wait")
		}
	}
	want := []string{"plugins", "uninstall substrate", "uninstall substrate-atelet", "uninstall substrate-podcert",
		"uninstall substrate-crds", "ate-setup delete", "wait"}
	if !slices.Equal(got, want) {
		t.Errorf("calls:\n got %q\nwant %q", got, want)
	}
}
