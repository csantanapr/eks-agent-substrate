package helmvalues

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/kustomize/kyaml/kio"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

const isoConfig = "apiVersion: kubelet.config.k8s.io/v1\nkind: CredentialProviderConfig\nproviders: []\n"

var isoVariant = Variant{Name: "iso", Pool: IsoPoolValue, BinDir: "/usr/libexec/kubernetes/kubelet/plugins", ConfigYAML: isoConfig}

func input() Input {
	return Input{
		Region: "us-west-2", SnapBucket: "c-snap-111122223333-us-west-2", AssetBucket: "c-assets-111122223333-us-west-2",
		SandboxClasses: "gvisor,microvm", ImageRepo: "ghcr.io/csantanapr/substrate", Tag: "v1.0.0-mode3.9f36a0d",
	}
}

// get walks v along keys.
func get(t *testing.T, v any, keys ...string) any {
	t.Helper()
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("%s: not an object in %v", k, v)
		}
		v = m[k]
	}
	return v
}

// roundTrip is v as a chart reads it: through its JSON values file.
func roundTrip(t *testing.T, v map[string]any) map[string]any {
	t.Helper()
	b, err := JSON(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBuildEKS(t *testing.T) {
	v, err := Build(input())
	if err != nil {
		t.Fatal(err)
	}
	s, a, p := roundTrip(t, v.Substrate), roundTrip(t, v.Atelet), roundTrip(t, v.Podcert)
	for name, want := range map[string]any{
		"snapshot location": "s3://c-snap-111122223333-us-west-2/",
		"microvm enabled":   true,
		"asset bucket":      "s3://c-assets-111122223333-us-west-2",
		"data plane":        "envoy",
		"registry":          "ghcr.io",
		"repository":        "csantanapr/substrate",
	} {
		var got any
		switch name {
		case "snapshot location":
			got = get(t, s, "ateApi", "snapshotLocation")
		case "microvm enabled":
			got = get(t, s, "sandboxConfigs", "microvm", "enabled")
		case "asset bucket":
			got = get(t, s, "sandboxConfigs", "microvm", "assetBucket")
		case "data plane":
			got = get(t, s, "atenetDataPlane")
		case "registry":
			got = get(t, s, "image", "registry")
		case "repository":
			got = get(t, a, "image", "repository")
		}
		if got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	// Both object-store plugins: S3 in the Region, no key Secret.
	for _, vals := range []map[string]any{s, a} {
		env := get(t, vals, "objectStorePlugin", "extraEnv").([]any)
		if len(env) != 2 || get(t, env[0], "value") != "s3" || get(t, env[1], "value") != "us-west-2" {
			t.Errorf("object-store env = %v", env)
		}
		if get(t, vals, "objectStorePlugin", "credentialsSecret") != nil {
			t.Error("the object-store plugin gets a credentials Secret; EKS Pod Identity needs none")
		}
	}
	if got := get(t, a, "atelet", "imageCredentialProviderConfig"); got != EKSCredentialProviderConfig {
		t.Errorf("credential provider config = %v", got)
	}
	terms := get(t, a, "atelet", "affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms").([]any)
	expr := get(t, terms[0], "matchExpressions").([]any)[0]
	if !reflect.DeepEqual(get(t, expr, "values"), []any{"gvisor", "microvm"}) {
		t.Errorf("atelet affinity = %v", expr)
	}
	if get(t, a, "atelet", "variants") != nil {
		t.Error("an atelet variant without the nitro class")
	}
	if get(t, s, "placement") != nil || get(t, p, "placement") != nil {
		t.Error("placement without CordonSystem")
	}
	if got := get(t, s, "postgres", "clientCertificates", "enabled"); got != false {
		t.Errorf("client certificates = %v, want false for RDS password logins", got)
	}
	ids := get(t, s, "atenetRouter", "ingressAllowedSPIFFEIDs").([]any)
	if len(ids) != 1 || ids[0] != AtenetClientID {
		t.Errorf("ingress IDs = %v", ids)
	}
}

func TestBuildPluginNeeds(t *testing.T) {
	in := input()
	in.Preview = []string{"ExternalVolumes", "NetworkWorkers"}
	in.CredentialProviders = []string{`{"name":"secretsmanager.aws","address":"credprovider-aws.credprovider-aws.svc:50051"}`}
	in.IngressIDs = []string{"spiffe://cluster.local/ns/openclaw/sa/gateway"}
	v, err := Build(in)
	if err != nil {
		t.Fatal(err)
	}
	s, a := roundTrip(t, v.Substrate), roundTrip(t, v.Atelet)
	want := []any{"ExternalVolumes", "NetworkWorkers"}
	if !reflect.DeepEqual(get(t, s, "preview"), want) || !reflect.DeepEqual(get(t, a, "preview"), want) {
		t.Errorf("preview = %v and %v, want %v in both releases", get(t, s, "preview"), get(t, a, "preview"), want)
	}
	p := get(t, s, "atenetEgress", "extraCredentialProviders").([]any)
	if len(p) != 1 || get(t, p[0], "name") != "secretsmanager.aws" {
		t.Errorf("credential providers = %v", p)
	}
	if ids := get(t, s, "atenetRouter", "ingressAllowedSPIFFEIDs").([]any); len(ids) != 2 {
		t.Errorf("ingress IDs = %v", ids)
	}
	in.CredentialProviders = []string{`{"name":"x"}`}
	if _, err := Build(in); err == nil || !strings.Contains(err.Error(), "address") {
		t.Errorf("a provider without an address: err = %v", err)
	}
}

func TestBuildNitroAndCordon(t *testing.T) {
	in := input()
	in.SandboxClasses = "gvisor,nitro"
	if _, err := Build(in); err == nil {
		t.Error("the nitro class without its credential provider config was accepted")
	}
	in.Variants = []Variant{isoVariant}
	in.CordonSystem = true
	v, err := Build(in)
	if err != nil {
		t.Fatal(err)
	}
	s, a, p := roundTrip(t, v.Substrate), roundTrip(t, v.Atelet), roundTrip(t, v.Podcert)
	vs := get(t, a, "atelet", "variants").([]any)
	if len(vs) != 1 || get(t, vs[0], "name") != "iso" || get(t, vs[0], "imageCredentialProviderBinDir") != isoVariant.BinDir {
		t.Errorf("variants = %v", vs)
	}
	if get(t, s, "sandboxConfigs", "microvm", "enabled") != false {
		t.Error("the microvm SandboxConfig without the microvm class")
	}
	for _, vals := range []map[string]any{s, p} {
		if get(t, vals, "placement", "nodeSelector", SystemInfraKey) != SystemInfraValue || get(t, vals, "podLabels", SystemInfraKey) != SystemInfraValue {
			t.Errorf("placement = %v, podLabels = %v", get(t, vals, "placement"), get(t, vals, "podLabels"))
		}
		if get(t, vals, "placement", "podLabels") != nil {
			t.Error("placement.podLabels, which the charts no longer have")
		}
	}
}

func TestBuildRefuses(t *testing.T) {
	for name, mod := range map[string]func(*Input){
		"no region":         func(in *Input) { in.Region = "" },
		"no class":          func(in *Input) { in.SandboxClasses = " , " },
		"unknown class":     func(in *Input) { in.SandboxClasses = "gvisor,kata" },
		"repo without host": func(in *Input) { in.ImageRepo = "csantanapr/substrate" },
		"repo with no path": func(in *Input) { in.ImageRepo = "ghcr.io" },
		"no tag":            func(in *Input) { in.Tag = "" },
	} {
		in := input()
		mod(&in)
		if _, err := Build(in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestRender renders the charts with the values, and checks the objects
// against what deploy/eks and AteSetupArgs make. It needs the charts and a
// helm binary: SUBSTRATE_CHARTS names the charts directory of the
// helm-charts-mode3 branch, and HELM the binary (helm on PATH by default).
func TestRender(t *testing.T) {
	charts := os.Getenv("SUBSTRATE_CHARTS")
	if charts == "" {
		t.Skip("SUBSTRATE_CHARTS is not set")
	}
	helm := os.Getenv("HELM")
	if helm == "" {
		helm = "helm"
	}
	in := input()
	in.SandboxClasses = "gvisor,microvm,nitro"
	in.Variants = []Variant{isoVariant}
	in.CordonSystem = true
	in.Preview = []string{"NetworkWorkers"}
	v, err := Build(in)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	render := func(release, chart, ns string, vals map[string]any) []*yaml.RNode {
		t.Helper()
		b, err := JSON(vals)
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(dir, chart+".json")
		if err := os.WriteFile(f, b, 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errb bytes.Buffer
		cmd := exec.Command(helm, "template", release, filepath.Join(charts, chart), "--namespace", ns, "--values", f)
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			t.Fatalf("helm template %s: %v\n%s", chart, err, errb.String())
		}
		nodes, err := (&kio.ByteReader{Reader: &out}).Read()
		if err != nil {
			t.Fatal(err)
		}
		return nodes
	}
	find := func(nodes []*yaml.RNode, kind, name string) *yaml.RNode {
		t.Helper()
		for _, n := range nodes {
			if n.GetKind() == kind && n.GetName() == name {
				return n
			}
		}
		t.Fatalf("no %s %s", kind, name)
		return nil
	}
	str := func(n *yaml.RNode, path string) string {
		t.Helper()
		v, err := n.Pipe(yaml.Lookup(strings.Split(path, ".")...))
		if err != nil || v == nil {
			t.Fatalf("%s: %v", path, err)
		}
		return strings.TrimSpace(v.MustString())
	}

	atelet := render(AteletRelease, "substrate-atelet", Namespace, v.Atelet)
	ds := find(atelet, "DaemonSet", "atelet")
	if got := str(ds, "spec.template.spec.affinity"); !strings.Contains(got, "- gvisor") || !strings.Contains(got, "- microvm") {
		t.Errorf("atelet affinity:\n%s", got)
	}
	if got := str(ds, "spec.template.spec.volumes"); !strings.Contains(got, EKSCredentialProviderConfig) {
		t.Errorf("atelet volumes do not mount the AL2023 credential provider:\n%s", got)
	}
	if got := str(ds, "spec.template.spec.initContainers"); !strings.Contains(got, "value: s3") || !strings.Contains(got, "value: us-west-2") {
		t.Errorf("atelet's object-store plugin is not on S3:\n%s", got)
	}
	if got := str(ds, "spec.template.spec.containers"); !strings.Contains(got, "--network-workers") {
		t.Error("atelet does not serve networked workers")
	}
	iso := find(atelet, "DaemonSet", "atelet-iso")
	if got := str(iso, "spec.template.spec.volumes"); !strings.Contains(got, isoVariant.BinDir) || !strings.Contains(got, "atelet-image-credential-provider-iso") {
		t.Errorf("atelet-iso volumes:\n%s", got)
	}
	find(atelet, "ServiceAccount", "atelet")
	find(atelet, "Service", "atelet-workers")

	substrate := render(SubstrateRelease, "substrate", Namespace, v.Substrate)
	api := find(substrate, "Deployment", "ate-api-server")
	find(substrate, "ServiceAccount", "ate-api-server")
	if got := str(api, "spec.template.spec.nodeSelector"); !strings.Contains(got, SystemInfraKey+": "+SystemInfraValue) {
		t.Errorf("ate-api-server nodeSelector:\n%s", got)
	}
	// The label the topology spread constraint selects by.
	if got := str(api, "spec.template.metadata.labels"); !strings.Contains(got, SystemInfraKey+": "+SystemInfraValue) {
		t.Errorf("ate-api-server pod labels:\n%s", got)
	}
	if got := str(find(substrate, "ConfigMap", "ate-api-server-envvars"), "data"); !strings.Contains(got, "s3://"+in.SnapBucket+"/") {
		t.Errorf("snapshot location:\n%s", got)
	}
	if got := str(find(substrate, "SandboxConfig", "microvm"), "spec"); !strings.Contains(got, "s3://"+in.AssetBucket+"/microvm-assets/") {
		t.Errorf("microvm SandboxConfig assets:\n%s", got)
	}
	if got := str(find(substrate, "NetworkPolicy", "atelet"), "spec.ingress"); !strings.Contains(got, "worker-svcs") {
		t.Error("the atelet NetworkPolicy does not admit networked workers")
	}

	podcert := render(PodcertRelease, "substrate-podcert", PodcertNamespace, v.Podcert)
	if got := str(find(podcert, "Deployment", "podcertificate-controller"), "spec.template.spec.nodeSelector"); !strings.Contains(got, SystemInfraKey) {
		t.Errorf("podcertificate-controller nodeSelector:\n%s", got)
	}
}

// A variant whose config is a file on the node (the nitro node group's
// AL2023 nodes) renders imageCredentialProviderConfig, and one with both or
// neither config is refused.
func TestBuildVariantConfigPath(t *testing.T) {
	in := input()
	in.SandboxClasses = "gvisor,nitro"
	in.Variants = []Variant{{Name: "iso", Pool: "nitro", BinDir: EKSCredentialProviderBinDir, ConfigPath: EKSCredentialProviderConfig}}
	v, err := Build(in)
	if err != nil {
		t.Fatal(err)
	}
	vs := get(t, roundTrip(t, v.Atelet), "atelet", "variants").([]any)
	if len(vs) != 1 || get(t, vs[0], "imageCredentialProviderConfig") != EKSCredentialProviderConfig || get(t, vs[0], "imageCredentialProviderConfigYAML") != nil {
		t.Errorf("variants = %v", vs)
	}
	for _, bad := range []Variant{
		{Name: "iso", Pool: "nitro", BinDir: "/b"},
		{Name: "iso", Pool: "nitro", BinDir: "/b", ConfigPath: "/c", ConfigYAML: "kind: x"},
	} {
		in.Variants = []Variant{bad}
		if _, err := Build(in); err == nil {
			t.Errorf("variant %+v was accepted", bad)
		}
	}
}
