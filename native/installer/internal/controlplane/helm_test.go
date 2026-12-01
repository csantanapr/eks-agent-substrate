package controlplane

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/csantanapr/eks-agent-substrate/native/installer/internal/helmvalues"
	"github.com/csantanapr/eks-agent-substrate/native/installer/internal/plugin"
)

// helmFixture is rdsFixture with the Helm method: a charts checkout with the
// files checkCharts looks for, a fake helm, and every --values file read
// while its command runs (installHelm deletes them after).
func helmFixture(t *testing.T, k *fakeKube) (Options, string, map[string]string) {
	t.Helper()
	o, tree := rdsFixture(t, k, "demo.us-west-2")
	charts := t.TempDir()
	for _, p := range []string{"charts/substrate-crds/Chart.yaml", "charts/substrate-podcert/Chart.yaml",
		"charts/substrate-atelet/Chart.yaml", "charts/substrate/Chart.yaml", "hack/tools/helm/go.mod"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(charts, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(charts, p), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	o.Method, o.Charts = MethodHelm, charts
	prevHelm := helmBinary
	t.Cleanup(func() { helmBinary = prevHelm })
	helmBinary = func(context.Context, io.Writer, string) (string, error) { return "/bin/helm", nil }
	values := map[string]string{}
	inner := runCommand
	runCommand = func(ctx context.Context, w io.Writer, c command) error {
		if f := flag(c.Argv, "--values"); f != "" {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Errorf("values file %s: %v", f, err)
			}
			if fi, err := os.Stat(f); err == nil && fi.Mode().Perm() != 0o600 {
				t.Errorf("values file %s mode %v", f, fi.Mode().Perm())
			}
			values[c.Argv[3]] = string(b)
		}
		return inner(ctx, w, c)
	}
	return o, tree, values
}

// steps are the commands that matter, in order, as short names.
func steps(k *fakeKube) []string {
	var out []string
	for _, c := range k.cmds {
		line := strings.Join(c.Argv, " ")
		switch {
		case c.Argv[0] == "/bin/helm":
			out = append(out, "helm "+c.Argv[3])
		case strings.Contains(line, "./cmd/ate-setup"):
			i := slices.Index(c.Argv, "./cmd/ate-setup")
			out = append(out, "ate-setup "+strings.Join(c.Argv[i+1:i+3], " "))
		case line == "kubectl apply -f -" && bytes.Contains(c.Stdin, []byte(`"kind":"Namespace"`)) && bytes.Contains(c.Stdin, []byte(`"name":"ate-system"`)):
			out = append(out, "namespace ate-system")
		case line == "kubectl apply -f -" && bytes.Contains(c.Stdin, []byte(`"namespace":"ate-system"`)) && bytes.Contains(c.Stdin, []byte(`"kind":"Secret"`)):
			out = append(out, "secret")
		}
	}
	return out
}

func TestHelmInstallOrder(t *testing.T) {
	k := &fakeKube{}
	o, tree, values := helmFixture(t, k)
	var log bytes.Buffer
	if err := installHelm(context.Background(), &log, o, "demo", "/k", tree); err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	want := []string{
		"namespace ate-system", "helm substrate-crds", "ate-setup create podcertificate-controller-cas", "helm substrate-podcert",
		"helm substrate-atelet",
		"ate-setup create actor-id-ca-pool", "ate-setup create actor-id-ca-certs", "ate-setup create jwt-authority-pool",
		"ate-setup create egress-mitm-ca-pool", "ate-setup create api-authentication-config",
		"secret", "secret", "secret", "helm substrate",
		"ate-setup deploy sandboxconfig",
	}
	if got := steps(k); !slices.Equal(got, want) {
		t.Errorf("steps:\n got %q\nwant %q", got, want)
	}
	if !strings.Contains(log.String(), ReadyLine) {
		t.Errorf("no ready line:\n%s", log.String())
	}
	// The charts get the release's namespaces and --wait where it matters.
	for _, c := range k.cmds {
		if c.Argv[0] != "/bin/helm" {
			continue
		}
		ns, wait := flag(c.Argv, "--namespace"), slices.Contains(c.Argv, "--wait")
		switch c.Argv[3] {
		case "substrate-podcert":
			if ns != helmvalues.PodcertNamespace || !wait {
				t.Errorf("podcert: %v", c.Argv)
			}
		case "substrate-atelet":
			if ns != helmvalues.Namespace || wait {
				t.Errorf("atelet: %v", c.Argv)
			}
		case "substrate":
			if ns != helmvalues.Namespace || !wait || flag(c.Argv, "--kube-context") != "demo" {
				t.Errorf("substrate: %v", c.Argv)
			}
		}
		// A rerun takes back the fields ate-setup's sandboxconfig step applied.
		if flag(c.Argv, "--server-side") != "true" || !slices.Contains(c.Argv, "--force-conflicts") {
			t.Errorf("helm without server-side apply and --force-conflicts: %v", c.Argv)
		}
		if !strings.Contains(strings.Join(c.Env, " "), "KUBECONFIG=/k") {
			t.Errorf("helm without the installer's kubeconfig: %v", c.Env)
		}
	}
	// The values, by name: S3, the pinning on Auto Mode with a system group.
	for _, want := range []string{`"snapshotLocation": "s3://demo-snap-111122223333-us-west-2/"`, `"ate.dev/workloadType": "ate-system-infra"`} {
		if !strings.Contains(values["substrate"], want) {
			t.Errorf("substrate values lack %s:\n%s", want, values["substrate"])
		}
	}
	if !strings.Contains(values["substrate-atelet"], helmvalues.EKSCredentialProviderConfig) {
		t.Errorf("atelet values:\n%s", values["substrate-atelet"])
	}
	// The values files are gone after the run.
	for _, c := range k.cmds {
		if f := flag(c.Argv, "--values"); f != "" {
			if _, err := os.Stat(f); err == nil {
				t.Errorf("values file %s left behind", f)
			}
		}
	}
}

// The passwords reach the cluster only in the Secrets' stdin: never an argv,
// an environment, a values file or the log.
func TestHelmInstallKeepsSecretsOutOfArgvAndLogs(t *testing.T) {
	k := &fakeKube{}
	o, tree, values := helmFixture(t, k)
	var log bytes.Buffer
	if err := installHelm(context.Background(), &log, o, "demo", "/k", tree); err != nil {
		t.Fatal(err)
	}
	var secrets [][]byte
	for _, c := range k.cmds {
		if bytes.Contains(c.Stdin, []byte(`"kind":"Secret"`)) && bytes.Contains(c.Stdin, []byte(`"namespace":"ate-system"`)) {
			secrets = append(secrets, c.Stdin)
		}
	}
	all := bytes.Join(secrets, nil)
	for _, name := range []string{helmvalues.PostgresOwnerSecret, helmvalues.PostgresReadWriteSecret, helmvalues.ServerCASecret} {
		if !bytes.Contains(all, []byte(`"name":"`+name+`"`)) {
			t.Errorf("no Secret %s", name)
		}
	}
	// Each login's connection string is in its own Secret, decoded.
	decoded := map[string]string{}
	for _, b := range secrets {
		var sec struct {
			Metadata struct{ Name string }
			Data     map[string]string
		}
		if err := json.Unmarshal(b, &sec); err != nil {
			t.Fatal(err)
		}
		for _, v := range sec.Data {
			d, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				t.Fatal(err)
			}
			decoded[sec.Metadata.Name] += string(d)
		}
	}
	if !strings.Contains(decoded[helmvalues.PostgresOwnerSecret], "substrate_owner_user:owner-"+fakeSecret+"@") ||
		!strings.Contains(decoded[helmvalues.PostgresReadWriteSecret], "substrate_readwrite_user_clone:rw-"+fakeSecret+"@") ||
		!strings.Contains(decoded[helmvalues.ServerCASecret], "BEGIN CERTIFICATE") {
		t.Errorf("Secrets hold %v", slices.Collect(maps.Keys(decoded)))
	}
	for _, pw := range passwords[1:] { // the logins; the master password stays in the bootstrap
		if strings.Contains(log.String(), pw) {
			t.Errorf("a password reached the log")
		}
		for _, v := range values {
			if strings.Contains(v, pw) {
				t.Error("a password is in a values file")
			}
		}
		for _, c := range k.cmds {
			if strings.Contains(strings.Join(c.Argv, " "), pw) {
				t.Errorf("a password is in argv: %v", c.Argv)
			}
			if c.Argv[0] == "/bin/helm" && strings.Contains(strings.Join(c.Env, " "), pw) {
				t.Errorf("a password is in helm's environment")
			}
		}
	}
	if strings.Contains(string(all), "admin-"+fakeSecret) || strings.Contains(string(all), base64.StdEncoding.EncodeToString([]byte("admin-"+fakeSecret))) {
		t.Error("the master password reached the substrate Secrets")
	}
}

func TestHelmInstallCarriesTheAteletVariant(t *testing.T) {
	k := &fakeKube{}
	o, tree, values := helmFixture(t, k)
	o.SandboxClasses = "gvisor,nitro"
	o.Needs.AteletVariants = []plugin.AteletVariant{{Name: "iso", Pool: "isolated", BinDir: "/usr/libexec/kubernetes/kubelet/plugins", ConfigYAML: "kind: CredentialProviderConfig\n"}}
	if err := installHelm(context.Background(), io.Discard, o, "demo", "/k", tree); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(values["substrate-atelet"], `"name": "iso"`) {
		t.Errorf("atelet values lack the variant:\n%s", values["substrate-atelet"])
	}
	if slices.Contains(steps(k), "ate-setup deploy sandboxconfig") {
		t.Error("staged microVM assets without the microvm class")
	}
}

func TestHelmMethodRefusals(t *testing.T) {
	o := opts()
	o.Method, o.Database, o.Overlay = MethodHelm, DatabaseBundled, "x"
	if err := Deploy(context.Background(), io.Discard, o); err == nil || !strings.Contains(err.Error(), "RDS only") {
		t.Errorf("helm with the bundled database: err = %v", err)
	}
	o.Database = DatabaseRDS
	if err := Deploy(context.Background(), io.Discard, o); err == nil || !strings.Contains(err.Error(), "needs --charts") {
		t.Errorf("helm without --charts: err = %v", err)
	}
	o.Charts = t.TempDir()
	if err := Deploy(context.Background(), io.Discard, o); err == nil || !strings.Contains(err.Error(), "Chart.yaml") {
		t.Errorf("helm with an empty --charts: err = %v", err)
	}
	o.Method = "kustomize"
	if err := Deploy(context.Background(), io.Discard, o); err == nil || !strings.Contains(err.Error(), "not ate-setup or helm") {
		t.Errorf("an unknown method: err = %v", err)
	}
}

// The Helm install renders the atelet variant of the run's NITRO_COMPUTE only.
func TestHelmInputPicksTheNitroComputeVariant(t *testing.T) {
	o := opts()
	o.Needs.AteletVariants = []plugin.AteletVariant{
		{Name: "iso", NitroCompute: plugin.NitroAutoMode, Pool: "isolated", BinDir: "/b", ConfigYAML: "c"},
		{Name: "iso", NitroCompute: plugin.NitroNodeGroup, Pool: "nitro", BinDir: "/etc/eks/image-credential-provider", ConfigPath: "/etc/eks/image-credential-provider/config.json"},
	}
	for mode, pool := range map[string]string{"": "isolated", plugin.NitroAutoMode: "isolated", plugin.NitroNodeGroup: "nitro"} {
		o.Plugin.NitroCompute = mode
		if vs := HelmInput(o).Variants; len(vs) != 1 || vs[0].Pool != pool {
			t.Errorf("NITRO_COMPUTE=%q: variants %+v", mode, vs)
		}
	}
}

// The charts follow the mode 3 fork: without a plugin whose Source is that
// release, the Helm method refuses before anything is fetched or applied.
func TestHelmMethodNeedsTheForkRelease(t *testing.T) {
	f := &deployFakes{}
	o := deployEnv(t, f)
	o.Method, o.Database, o.Charts = MethodHelm, DatabaseRDS, t.TempDir()
	for _, p := range []string{"charts/substrate-crds/Chart.yaml", "charts/substrate-podcert/Chart.yaml",
		"charts/substrate-atelet/Chart.yaml", "charts/substrate/Chart.yaml", "hack/tools/helm/go.mod"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(o.Charts, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(o.Charts, p), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	err := Deploy(context.Background(), io.Discard, o)
	if err == nil || !strings.Contains(err.Error(), "mode 3 fork's release only") || !strings.Contains(err.Error(), "--plugins mode3 or mode3-iso") {
		t.Errorf("Helm method on the upstream release: err = %v", err)
	}
	if len(f.trees) != 0 {
		t.Errorf("fetched %v before refusing", f.trees)
	}
}
