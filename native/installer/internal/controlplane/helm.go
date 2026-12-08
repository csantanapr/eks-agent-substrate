package controlplane

// The Helm install of the control plane (--control-plane-method helm): Agent
// Substrate's charts, from a checkout of csantanapr/substrate's
// helm-charts-mode3 branch (Options.Charts), in place of `ate-setup deploy
// ate-system`. The values come from helmvalues, which keeps them to what
// deploy/eks and AteSetupArgs make. ate-setup, from the pinned tree, still
// creates what a chart cannot: the CA and key pools, and the microVM assets
// in S3.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/csantanapr/eks-agent-substrate/native/installer/internal/awsx"
	"github.com/csantanapr/eks-agent-substrate/native/installer/internal/helmvalues"
)

// Control plane install methods, for Options.Method.
const (
	MethodAteSetup = "ate-setup"
	MethodHelm     = "helm"
)

// method is Method with the default applied.
func (o Options) method() string {
	if o.Method == "" {
		return MethodAteSetup
	}
	return o.Method
}

// The charts, under Options.Charts, and the Go tool module that pins helm.
const (
	chartsDir  = "charts"
	helmModule = "hack/tools/helm"
)

// The lines the Helm install prints.
const (
	HelmLine       = "Using helm "
	HelmValuesLine = "Writing chart values to "
	HelmSecretLine = "Writing the database Secrets in " + helmvalues.Namespace
)

// The key pools and configs ate-setup creates before the substrate chart,
// which reads them by name (charts/substrate/README.md).
var keyPools = []string{
	"actor-id-ca-pool", "actor-id-ca-certs", "jwt-authority-pool",
	"egress-mitm-ca-pool", "api-authentication-config",
}

// helmTimeout bounds each `helm upgrade --install --wait`.
const helmTimeout = "10m"

// checkCharts fails unless dir holds the charts and the helm tool module, so
// a wrong --charts stops before anything changes.
func checkCharts(dir string) error {
	if dir == "" {
		return errors.New("--control-plane-method helm needs --charts: a checkout of csantanapr/substrate's helm-charts-mode3 branch")
	}
	for _, p := range []string{
		filepath.Join(chartsDir, helmvalues.CRDsRelease, "Chart.yaml"),
		filepath.Join(chartsDir, "substrate-podcert", "Chart.yaml"),
		filepath.Join(chartsDir, "substrate-atelet", "Chart.yaml"),
		filepath.Join(chartsDir, "substrate", "Chart.yaml"),
		filepath.Join(helmModule, "go.mod"),
	} {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			return fmt.Errorf("--charts %s: %w", dir, err)
		}
	}
	return nil
}

// goEnv is the environment of every go command (AGENTS.md).
var goEnv = []string{"GOTOOLCHAIN=local", "GOPROXY=direct", "GOSUMDB=off"}

// helmBinary builds helm from the charts checkout's own tool module, which
// pins its version, and returns its path.
var helmBinary = func(ctx context.Context, w io.Writer, charts string) (string, error) {
	var out bytes.Buffer
	if err := runCommand(ctx, w, command{Dir: filepath.Join(charts, helmModule), Env: goEnv, Stdout: &out,
		Argv: []string{"go", "tool", "-n", "helm"}}); err != nil {
		return "", fmt.Errorf("build helm from %s: %w", helmModule, err)
	}
	return strings.TrimSpace(out.String()), nil
}

// HelmInput is the helmvalues input for o: its buckets, classes and release,
// the merged plugin needs, and the system node group pinning AteSetupArgs
// gives with --cordon-system-infra-components.
func HelmInput(o Options) helmvalues.Input {
	in := helmvalues.Input{
		Region: o.Region, SnapBucket: o.SnapBucket, AssetBucket: o.AssetBucket,
		SandboxClasses: o.SandboxClasses, ImageRepo: o.ImageRepo, Tag: o.Tag,
		Preview: o.Needs.Preview, CredentialProviders: o.Needs.CredentialProviders, IngressIDs: o.Needs.IngressIDs,
		CordonSystem: o.db() == DatabaseRDS && o.AutoMode && o.systemPool,
	}
	// The variants of the run's NITRO_COMPUTE only: atelet-iso on Auto
	// Mode's isolated nodes, or on the nitro node group.
	for _, v := range o.Needs.AteletVariantsFor(o.Plugin.NitroCompute) {
		in.Variants = append(in.Variants, helmvalues.Variant{
			Name: v.Name, Pool: v.Pool, BinDir: v.BinDir, ConfigYAML: v.ConfigYAML, ConfigPath: v.ConfigPath,
		})
	}
	return in
}

// installHelm is install with the charts: the StorageClass and the RDS
// bootstrap as install does them, then the charts in their order.
func installHelm(ctx context.Context, w io.Writer, o Options, kubeContext, kc, tree string) error {
	if o.db() != DatabaseRDS {
		return errors.New("--control-plane-method helm installs on RDS only: the charts bring no PostgreSQL")
	}
	env := AteSetupEnv(o, kc)
	if err := autoNodes(ctx, w, o, kc); err != nil {
		return err
	}
	if o.clusterOwned {
		if err := applyStorageClass(ctx, w, o, kc); err != nil {
			return err
		}
	}
	dsnEnv, cleanup, err := prepareRDS(ctx, w, &o, kc, tree)
	defer cleanup()
	if err != nil {
		return err
	}
	values, err := helmvalues.Build(HelmInput(o))
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "substrate-eks-helm-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	fmt.Fprintln(w, HelmValuesLine+dir)
	files := map[string]map[string]any{
		helmvalues.PodcertRelease:   values.Podcert,
		helmvalues.AteletRelease:    values.Atelet,
		helmvalues.SubstrateRelease: values.Substrate,
	}
	for name, v := range files {
		b, err := helmvalues.JSON(v)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, name+".json"), b, 0o600); err != nil {
			return err
		}
	}
	helm, err := helmBinary(ctx, w, o.Charts)
	if err != nil {
		return err
	}
	fmt.Fprintln(w, HelmLine+helm)
	kenv := append(awsx.ProfileEnv(o.Profile), "KUBECONFIG="+kc)
	upgrade := func(release, chart, namespace string, wait bool, values string) error {
		// --force-conflicts: `ate-setup deploy sandboxconfig` applies the
		// CRDs, the sandboxconfig-assets policy and the microvm SandboxConfig
		// with server-side apply too, as field manager ate-setup. They are the
		// same objects (the chart copies follow the manifests), so a rerun
		// takes their fields back instead of failing on the conflict.
		argv := []string{helm, "upgrade", "--install", release, filepath.Join(o.Charts, chartsDir, chart),
			"--namespace", namespace, "--kube-context", kubeContext, "--server-side", "true", "--force-conflicts"}
		if values != "" {
			argv = append(argv, "--values", filepath.Join(dir, values+".json"))
		}
		if wait {
			argv = append(argv, "--wait", "--timeout", helmTimeout)
		}
		fmt.Fprintln(w, "$ helm "+strings.Join(argv[1:], " "))
		return runCommand(ctx, w, command{Env: kenv, Argv: argv})
	}
	ateSetup := func(args ...string) error {
		argv := append([]string{"go", "run", "./cmd/ate-setup"}, args...)
		argv = append(argv, "--context", kubeContext)
		fmt.Fprintln(w, "$ "+strings.Join(argv, " "))
		return run(ctx, w, tree, env, argv...)
	}

	// ate-system first: it holds the substrate-crds release's record too.
	if err := runCommand(ctx, w, command{Env: kenv, Stdin: manifest("Namespace", "", helmvalues.Namespace, nil),
		Argv: []string{"kubectl", "apply", "-f", "-"}}); err != nil {
		return err
	}
	if err := upgrade(helmvalues.CRDsRelease, helmvalues.CRDsRelease, helmvalues.Namespace, true, ""); err != nil {
		return err
	}
	if err := ateSetup("create", "podcertificate-controller-cas"); err != nil {
		return err
	}
	if err := upgrade(helmvalues.PodcertRelease, "substrate-podcert", helmvalues.PodcertNamespace, true, helmvalues.PodcertRelease); err != nil {
		return err
	}
	// atelet before the API server, as the version skew policy upgrades
	// them. Not waited for: atelet is ready once it reaches the API server.
	if err := upgrade(helmvalues.AteletRelease, "substrate-atelet", helmvalues.Namespace, false, helmvalues.AteletRelease); err != nil {
		return err
	}
	for _, p := range keyPools {
		if err := ateSetup("create", p); err != nil {
			return err
		}
	}
	fmt.Fprintln(w, HelmSecretLine)
	secrets, err := databaseSecrets(dsnEnv, o.caFile)
	if err != nil {
		return err
	}
	for _, s := range secrets {
		if err := runCommand(ctx, w, command{Env: kenv, Stdin: s, Stdout: io.Discard,
			Argv: []string{"kubectl", "apply", "-f", "-"}}); err != nil {
			return err
		}
	}
	if err := upgrade(helmvalues.SubstrateRelease, "substrate", helmvalues.Namespace, true, helmvalues.SubstrateRelease); err != nil {
		return err
	}
	if strings.Contains(","+o.SandboxClasses+",", ",microvm,") {
		// The chart applies the microvm SandboxConfig; ate-setup stages its
		// assets in the asset bucket (the EKS patch) and applies the same one.
		if err := ateSetup("deploy", "sandboxconfig", "--sandbox-classes=microvm"); err != nil {
			return err
		}
	}
	fmt.Fprintln(w, ReadyLine)
	return nil
}

// databaseSecrets are the Secrets the substrate chart reads the RDS
// connection strings and CA from, made from prepareRDS's environment (the
// connection strings, which carry the passwords) and the CA file. They go to
// kubectl's stdin, never an argument.
func databaseSecrets(dsnEnv []string, caFile string) ([][]byte, error) {
	dsn := map[string]string{}
	for _, kv := range dsnEnv {
		k, v, _ := strings.Cut(kv, "=")
		dsn[k] = v
	}
	owner, rw := dsn["ATE_API_POSTGRES_OWNER_CONNECTION_STRING"], dsn["ATE_API_POSTGRES_READ_WRITE_CONNECTION_STRING"]
	if owner == "" || rw == "" {
		return nil, errors.New("the RDS bootstrap returned no connection strings")
	}
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	ns := helmvalues.Namespace
	return [][]byte{
		manifest("Secret", ns, helmvalues.PostgresOwnerSecret, map[string]string{helmvalues.PostgresOwnerKey: b64(owner)}),
		manifest("Secret", ns, helmvalues.PostgresReadWriteSecret, map[string]string{helmvalues.PostgresReadWriteKey: b64(rw)}),
		manifest("Secret", ns, helmvalues.ServerCASecret, map[string]string{helmvalues.ServerCAKey: b64(string(ca))}),
	}, nil
}

// helmReleases are the releases in the order installHelm installs them, with
// their namespaces.
var helmReleases = []struct{ name, namespace string }{
	{helmvalues.CRDsRelease, helmvalues.Namespace},
	{helmvalues.PodcertRelease, helmvalues.PodcertNamespace},
	{helmvalues.AteletRelease, helmvalues.Namespace},
	{helmvalues.SubstrateRelease, helmvalues.Namespace},
}

// uninstallHelm uninstalls the releases in reverse order. A release that is
// not there is done: a rerun resumes.
func uninstallHelm(ctx context.Context, w io.Writer, o Options, kubeContext, kc string) error {
	if err := checkCharts(o.Charts); err != nil {
		return err
	}
	helm, err := helmBinary(ctx, w, o.Charts)
	if err != nil {
		return err
	}
	env := append(awsx.ProfileEnv(o.Profile), "KUBECONFIG="+kc)
	for i := len(helmReleases) - 1; i >= 0; i-- {
		r := helmReleases[i]
		argv := []string{helm, "uninstall", r.name, "--namespace", r.namespace, "--kube-context", kubeContext,
			"--ignore-not-found", "--wait", "--timeout", helmTimeout}
		fmt.Fprintln(w, "$ helm "+strings.Join(argv[1:], " "))
		if err := runCommand(ctx, w, command{Env: env, Argv: argv}); err != nil {
			return err
		}
	}
	return nil
}
