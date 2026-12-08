// Package controlplane installs the Substrate control plane with upstream's
// ate-setup, the step substrate-gke's snapshot.Builder.DeployAteSystem builds.
//
// substrate-gke composes that step as a `bash -c` line (fetch the tree, add
// the overlay, export the kubeconfig, run ate-setup). Here each part is a Go
// function, and the installer runs them by re-executing itself
// (--deploy-control-plane), so the step has no shell text at all: every child
// process is started from an argv.
package controlplane

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/csantanapr/eks-agent-substrate/native/installer/internal/awsx"
	"github.com/csantanapr/eks-agent-substrate/native/installer/internal/eksoverlay"
	"github.com/csantanapr/eks-agent-substrate/native/installer/internal/plugin"
)

// Lines the deploy prints for the progress checklist (steps.ControlPlane).
const (
	FetchLine    = "Fetching substrate "
	CachedLine   = "Using cached substrate "
	KubeconfLine = "Writing kubeconfig "
	PrereqLine   = "Applying cluster prerequisites: "
	ReadyLine    = "Substrate control plane is ready"
)

// DefaultRepo is upstream's repository.
const DefaultRepo = plugin.UpstreamRepo

// AtenetClientID is the ingress client every install admits: `kubectl ate
// proxy`'s ServiceAccount.
const AtenetClientID = "spiffe://cluster.local/ns/ate-system/sa/atenet-client"

// PluginsLine is printed when Deploy has resolved the plugins it carries.
const PluginsLine = "Control plane carries plugins: "

// completeMarker records a finished fetch, as substrate-gke's CompleteMarker.
const completeMarker = ".substrate-eks-fetched"

// Options are the install answers.
type Options struct {
	Cluster, Region, Profile string
	// Tag and ImageRepo are the --tag release; Deploy and Delete replace
	// them, and set Repo, with the install's one release (resolvePlugins).
	Tag, Repo, ImageRepo    string
	SnapBucket, AssetBucket string
	SandboxClasses          string
	// AutoMode, read off the cluster by Deploy, pins the control plane to
	// the system node group (--cordon-system-infra-components) with RDS when
	// the cluster has one, and picks the StorageClass's EBS driver
	// (storageclass.go).
	AutoMode bool
	// Database is DatabaseRDS (the default, also when empty) or
	// DatabaseBundled; main.go sets it from --database.
	Database string
	// TreeRoot is where the pinned tree is cached; Overlay is deploy/eks.
	TreeRoot, Overlay string
	// Plugins are the plugins (--plugins) whose needs this install must
	// carry, besides those the cluster records as installed. Deploy resolves
	// both into Needs and records them once the install is ready.
	Plugins []string
	// Needs are the merged plugin needs AteSetupArgs adds: preview gates,
	// credential providers, ingress clients. Deploy sets it.
	Needs plugin.Needs
	// Plugin carries the paths and tags a plugin's removal needs; Delete
	// removes every recorded plugin before ate-system.
	Plugin plugin.Options
	// Method is how the control plane is installed: MethodAteSetup (the
	// default, also when empty) runs `ate-setup deploy ate-system`, and
	// MethodHelm installs Agent Substrate's Helm charts from Charts, a
	// checkout of csantanapr/substrate's helm-charts-mode3 branch (helm.go).
	Method, Charts string

	// caFile is the RDS CA bundle Deploy downloaded, for ate-setup.
	caFile string
	// systemPool is a node labeled ate.dev/pool=system, read with RDS
	// (prepareRDS): without one, on Auto Mode, nothing is cordoned.
	systemPool bool
	// clusterOwned is a cluster this installer created, read by Deploy;
	// volumeTags are the owner tag and TAGS, for the StorageClass.
	clusterOwned bool
	volumeTags   map[string]string
	// ref is what FetchTree checks out: the release's Ref. overlayDigest is
	// eksoverlay.Digest of Overlay, which the tree is keyed by.
	ref, overlayDigest string
}

// db is Database with the default applied.
func (o Options) db() string {
	if o.Database == "" {
		return DatabaseRDS
	}
	return o.Database
}

// DefaultTreeRoot is under the user cache dir, like substrate-gke's managed tree.
func DefaultTreeRoot() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "substrate-eks", "trees")
}

// command is one child process: an argv, never shell text. A secret reaches
// a child only through Env or Stdin.
type command struct {
	Dir   string
	Env   []string
	Stdin []byte
	// Stdout, when set, takes stdout instead of the deploy's writer.
	Stdout io.Writer
	Argv   []string
}

// runCommand starts every child process the deploy makes. Tests replace it
// to see each argv, environment and stdin.
var runCommand = func(ctx context.Context, w io.Writer, c command) error {
	cmd := exec.CommandContext(ctx, c.Argv[0], c.Argv[1:]...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = c.Dir, w, w
	if c.Stdout != nil {
		cmd.Stdout = c.Stdout
	}
	if c.Stdin != nil {
		cmd.Stdin = bytes.NewReader(c.Stdin)
	}
	cmd.Env = append(os.Environ(), c.Env...)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", strings.Join(c.Argv[:min(len(c.Argv), 3)], " "), err)
	}
	return nil
}

func run(ctx context.Context, w io.Writer, dir string, env []string, argv ...string) error {
	return runCommand(ctx, w, command{Dir: dir, Env: env, Argv: argv})
}

// FetchTree checks repo out at ref into dir unless a finished fetch is there.
// A ref is a tag or branch (a shallow `git clone --branch`), or a full commit
// id (`git init`, then a shallow fetch of that commit and a detached
// checkout): a fork can pin a commit it never tagged, which `clone --branch`
// cannot fetch. It works in a staging directory and renames it, so an
// interrupted fetch is never mistaken for a finished one.
func FetchTree(ctx context.Context, w io.Writer, dir, repo, ref string) error {
	if _, err := os.Stat(filepath.Join(dir, completeMarker)); err == nil {
		fmt.Fprintln(w, CachedLine+ref+" at "+dir)
		return nil
	}
	fmt.Fprintln(w, FetchLine+ref+" from "+repo)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(dir), filepath.Base(dir)+".stage-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if isCommitID(ref) {
		for _, argv := range [][]string{
			{"git", "init", "--quiet", "--initial-branch=substrate", stage},
			{"git", "-C", stage, "fetch", "--quiet", "--depth", "1", repo, ref},
			{"git", "-C", stage, "checkout", "--quiet", "--detach", "FETCH_HEAD"},
		} {
			if err := run(ctx, w, "", nil, argv...); err != nil {
				return err
			}
		}
	} else if err := run(ctx, w, "", nil, "git", "clone", "--quiet", "--depth", "1", "--branch", ref, repo, stage); err != nil {
		return err
	}
	// Keep the marker out of git status, so builds are not stamped -dirty.
	if f, err := os.OpenFile(filepath.Join(stage, ".git", "info", "exclude"), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644); err == nil {
		fmt.Fprintln(f, "/"+completeMarker)
		f.Close()
	}
	if err := os.WriteFile(filepath.Join(stage, completeMarker), []byte(ref+"\n"), 0o644); err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.Rename(stage, dir)
}

// isCommitID reports a full 40-character hexadecimal commit id.
func isCommitID(ref string) bool {
	if len(ref) != 40 {
		return false
	}
	for _, c := range ref {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

// AteSetupArgs are the `ate-setup deploy ate-system` flags for EKS. The
// connection strings are not among them: they carry passwords, so they go in
// the environment.
//
// Plugin needs (o.Needs) add to them: more ingress
// clients, more credential providers after the bundled k8s.io one (one
// object, or a JSON array of several), and --preview gates.
func AteSetupArgs(o Options, kubeContext string) []string {
	ids := append([]string{AtenetClientID}, o.Needs.IngressIDs...)
	providers := `{"name":"k8s.io"}`
	if len(o.Needs.CredentialProviders) > 0 {
		providers = "[" + strings.Join(append([]string{providers}, o.Needs.CredentialProviders...), ",") + "]"
	}
	var extra []string
	if len(o.Needs.Preview) > 0 {
		extra = append(extra, "--preview="+strings.Join(o.Needs.Preview, ","))
	}
	switch {
	case o.db() == DatabaseRDS:
		extra = append(extra, "--ateapi-postgres-server-ca-file", o.caFile)
		// The Auto Mode system node group is tainted, so other pods go to
		// Auto Mode nodes; this pins every control plane Deployment there,
		// with the matching toleration (AUTO_MODE=on). Not without a system
		// group (NODE_GROUPS=none): the control plane then runs on Auto
		// Mode's nodes. Not with the bundled PostgreSQL: ate-setup then also
		// needs a dedicated ate.dev/workloadType=ate-postgres pool, which no
		// cluster here has.
		if o.AutoMode && o.systemPool {
			extra = append(extra, "--cordon-system-infra-components")
		}
	case o.db() == DatabaseBundled:
		// EKS has no default class (its gp2 one is not the default), and on
		// a cluster this installer did not create the default may be any.
		extra = append(extra, "--ateapi-postgres-storage-class", StorageClassName(o.AutoMode))
	}
	return append([]string{
		"run", "./cmd/ate-setup", "deploy", "ate-system",
		"--context", kubeContext,
		"--image-repo", o.ImageRepo, "--image-tag", o.Tag,
		"--storage-bucket-name", o.SnapBucket,
		"--snapshot-location", "s3://" + o.SnapBucket + "/",
		"--credential-provider", providers,
		"--ingress-allowed-spiffe-ids", strings.Join(ids, ","),
		"--sandbox-classes", o.SandboxClasses,
		"--rollout-timeout", "5m",
	}, extra...)
}

// Database choices for Options.Database.
const (
	DatabaseRDS     = "rds"
	DatabaseBundled = "bundled"
)

// AteSetupEnv is the environment of the ate-setup run. It holds names only,
// never a secret; with RDS, Deploy adds the connection strings to it.
func AteSetupEnv(o Options, kubeconfig string) []string {
	return append(awsx.ProfileEnv(o.Profile),
		"KUBECONFIG="+kubeconfig,
		"AWS_REGION="+o.Region,
		// The EKS code patch (deploy/eks/patches): stage microVM assets in S3.
		"ATE_INSTALL_STORAGE_BACKEND=s3",
		"ATE_ASSET_BUCKET="+o.AssetBucket,
		"NO_DEV_ENV=1",
		// ate-setup would otherwise prefer an exported context over --context.
		"KUBECTL_CONTEXT=",
		// Carlos's build hosts sinkhole proxy.golang.org.
		"GOTOOLCHAIN=local",
		"GOFLAGS=-mod=vendor",
	)
}

// Deploy fetches the tree, adds deploy/eks, writes the installer's own
// kubeconfig and runs ate-setup, on RDS (bootstrapped first) or the bundled
// PostgreSQL.
func Deploy(ctx context.Context, w io.Writer, o Options) error {
	// ate-setup stages the microVM assets in AssetBucket (AteSetupEnv); an
	// empty one fails only minutes into the run.
	if o.Cluster == "" || o.Region == "" || o.SnapBucket == "" || o.AssetBucket == "" || o.Overlay == "" {
		return errors.New("cluster, region, snapshot bucket, asset bucket and overlay are required")
	}
	if db := o.db(); db != DatabaseRDS && db != DatabaseBundled {
		return fmt.Errorf("database %q is not %s or %s", db, DatabaseRDS, DatabaseBundled)
	}
	switch o.method() {
	case MethodAteSetup:
	case MethodHelm:
		if o.db() != DatabaseRDS {
			return errors.New("--control-plane-method helm installs on RDS only: the charts bring no PostgreSQL")
		}
		if err := checkCharts(o.Charts); err != nil {
			return err
		}
	default:
		return fmt.Errorf("control plane method %q is not %s or %s", o.Method, MethodAteSetup, MethodHelm)
	}
	cl, err := describeCluster(ctx, o.Profile, o.Region, o.Cluster)
	if err != nil {
		return err
	}
	// Read Auto Mode and ownership off the cluster itself rather than
	// trusting a flag, so a direct --deploy-control-plane run cannot pick the
	// wrong StorageClass, volume tags or cordon setting.
	o.AutoMode, o.clusterOwned = cl.AutoMode, cl.CreatedByInstaller(o.Region)
	tags, ok := os.LookupEnv("TAGS")
	if !ok {
		tags = DefaultTags
	}
	if o.volumeTags, err = volumeTags(o.Cluster, o.Region, tags); err != nil {
		return err
	}
	// The kubeconfig first: the plugin record is read off the cluster, and
	// a plugin may replace the release the tree is fetched from (mode 3).
	kc := awsx.KubeconfigPath(o.Cluster, o.Region)
	fmt.Fprintln(w, KubeconfLine+kc)
	if err := writeKubeconfig(kc, cl, o.Region, o.Profile); err != nil {
		return err
	}
	if o.overlayDigest, err = overlayDigest(o.Overlay); err != nil {
		return err
	}
	po := o.pluginOptions(kc, cl.AutoMode)
	ids, err := resolvePlugins(ctx, w, &o, &po)
	if err != nil {
		return err
	}
	// The charts (helm-charts-mode3) follow the mode 3 fork's manifests:
	// atelet gets --network-workers, which no upstream release's atelet
	// knows. A plugin's Source is the only way to that release.
	if o.method() == MethodHelm && o.Needs.Source == nil {
		return fmt.Errorf("--control-plane-method helm installs the mode 3 fork's release only (its charts pass atelet flags upstream %s lacks): add --plugins mode3 or mode3-iso, or use --control-plane-method %s", o.Tag, MethodAteSetup)
	}
	// Before anything is fetched or applied: a chosen plugin whose own
	// deploy would refuse this run's NITRO_COMPUTE (another than the record
	// holds for it, as on a wizard rerun with another one) is refused with
	// the ways out. It comes first, so on a cluster without Auto Mode a
	// node-group record run with auto-mode gets this, not the Auto Mode
	// refusal below. The record is read only for such a plugin; one that is
	// only recorded is not deployed, so not checked.
	if err := checkNitroRecord(ctx, w, po, o.Plugins); err != nil {
		return err
	}
	// So does a control plane carrying a plugin that cannot run here (the
	// AWS Nitro sandbox class's, off Auto Mode), which would install its
	// release for nothing. Only a deploy refuses: Delete shares
	// resolvePlugins, and a removal is always the way out.
	for _, id := range ids {
		p, _ := plugin.Get(id)
		if why := p.AutoModeProblem(po); why != "" {
			return fmt.Errorf("plugin %s %s; %s has EKS Auto Mode off", p.ID, why, o.Cluster)
		}
	}
	// So is one that cannot run on Karpenter's nodes where a node group it
	// runs on is a Karpenter NodePool (plugin.KarpenterProblem). The pools
	// are read only for such a plugin, and a failed read stops the deploy.
	if err := karpenterRefusal(ctx, w, po, o.Cluster, ids); err != nil {
		return err
	}
	// Before anything changes: an installed control plane keeps its release.
	if err := SameRelease(ctx, kc, o.Cluster, po.Release); err != nil {
		return err
	}
	tree := po.Tree
	if err := fetchTree(ctx, w, tree, o.Repo, o.ref); err != nil {
		return err
	}
	if o.Needs.Source != nil && o.Needs.Source.Commit != "" {
		if err := checkCommit(ctx, tree, o.Needs.Source.Commit); err != nil {
			return err
		}
	}
	if err := applyOverlay(w, tree, o.Overlay, o.Region); err != nil {
		return err
	}
	installFn := install
	if o.method() == MethodHelm {
		installFn = installHelm
	}
	if err := installFn(ctx, w, o, cl.Name, kc, tree); err != nil {
		return err
	}
	if len(ids) > 0 {
		return recordPlugins(ctx, w, po, ids...)
	}
	return nil
}

// karpenterRefusal refuses a plugin of ids with NoKarpenter whose node
// group is a Karpenter NodePool on the cluster.
func karpenterRefusal(ctx context.Context, w io.Writer, po plugin.Options, cluster string, ids []string) error {
	var ps []plugin.Plugin
	for _, id := range ids {
		if p, _ := plugin.Get(id); p.NoKarpenter != "" {
			ps = append(ps, p)
		}
	}
	if len(ps) == 0 {
		return nil
	}
	inv, err := readPools(ctx, w, po)
	if err != nil {
		return err
	}
	for _, p := range ps {
		if err := plugin.KarpenterProblem(p, cluster, inv.NodePoolNames()); err != nil {
			return err
		}
	}
	return nil
}

// Seams replaced in tests (with describeCluster and deleteRun in delete.go).
var (
	// readPools is the cluster's pool inventory, through the installer's
	// kubeconfig (po.Kubeconfig).
	readPools        = plugin.NodePools
	writeKubeconfig  = awsx.WriteKubeconfig
	fetchTree        = FetchTree
	applyOverlay     = eksoverlay.Apply
	overlayDigest    = eksoverlay.Digest
	loadRecord       = plugin.LoadRecord
	checkNitroRecord = plugin.CheckNitroRecord
	recordPlugins    = plugin.AddToRecord
	removePlugins    = plugin.Run
)

// pluginOptions is what plugin code gets for this install, on o's release.
func (o Options) pluginOptions(kc string, autoMode bool) plugin.Options {
	po := o.Plugin
	po.Cluster, po.Region, po.Profile = o.Cluster, o.Region, o.Profile
	po.Release = plugin.Release{Tag: o.Tag, ImageRepo: o.ImageRepo, Repo: o.Repo, Ref: o.ref}
	po.TreeRoot, po.OverlayDigest, po.Kubeconfig, po.AutoMode = o.TreeRoot, o.overlayDigest, kc, autoMode
	return po
}

// resolvePlugins sets o.Needs from the recorded plugins plus o.Plugins, and
// the release, o's and po's, to the install's one release (a plugin's Source
// replaces the --tag one). It returns every plugin ID the install now
// carries, in install order. A record with keys this installer does not
// know is refused (plugin.Record.CheckKeys), before Deploy or Delete writes
// anything: Deploy records the plugins it carries and Delete removes them,
// and either write of the record would drop those keys.
func resolvePlugins(ctx context.Context, w io.Writer, o *Options, po *plugin.Options) ([]string, error) {
	rec, err := loadRecord(ctx, w, *po)
	if err != nil {
		return nil, err
	}
	if err := rec.CheckKeys(); err != nil {
		return nil, err
	}
	ps, err := plugin.Resolve(append(rec.Plugins, o.Plugins...))
	if err != nil {
		return nil, err
	}
	if o.Needs, err = plugin.Merge(ps); err != nil {
		return nil, err
	}
	var ids []string
	for _, p := range ps {
		ids = append(ids, p.ID)
	}
	if len(ids) > 0 {
		fmt.Fprintln(w, PluginsLine+strings.Join(ids, ", "))
	}
	po.Release = o.Needs.Release(o.Tag, o.ImageRepo).Locate(o.TreeRoot, o.overlayDigest, o.Region)
	o.Tag, o.ImageRepo, o.Repo, o.ref = po.Tag, po.ImageRepo, po.Repo, po.Ref
	return ids, nil
}

// checkCommit fails unless tree is checked out at commit: a Source pins the
// commit its tag must name, so a moved tag is caught.
var checkCommit = func(ctx context.Context, tree, commit string) error {
	var out bytes.Buffer
	if err := runCommand(ctx, io.Discard, command{Dir: tree, Stdout: &out, Argv: []string{"git", "rev-parse", "HEAD"}}); err != nil {
		return err
	}
	if got := strings.TrimSpace(out.String()); got != commit {
		return fmt.Errorf("the tree at %s is commit %s, not the pinned %s", tree, got, commit)
	}
	return nil
}

// install is the deploy after the kubeconfig: the StorageClass, the
// database, then ate-setup. The bundled PostgreSQL needs the class; a cluster
// this installer created gets it as its default class with RDS too (R1).
func install(ctx context.Context, w io.Writer, o Options, kubeContext, kc, tree string) error {
	env := AteSetupEnv(o, kc)
	if err := autoNodes(ctx, w, o, kc); err != nil {
		return err
	}
	if o.db() == DatabaseBundled || o.clusterOwned {
		if err := applyStorageClass(ctx, w, o, kc); err != nil {
			return err
		}
	}
	if o.db() == DatabaseRDS {
		dsnEnv, cleanup, err := prepareRDS(ctx, w, &o, kc, tree)
		defer cleanup()
		if err != nil {
			return err
		}
		env = append(env, dsnEnv...)
	}
	argv := append([]string{"go"}, AteSetupArgs(o, kubeContext)...)
	fmt.Fprintln(w, "$ "+strings.Join(argv, " "))
	if err := run(ctx, w, tree, env, argv...); err != nil {
		return err
	}
	fmt.Fprintln(w, ReadyLine)
	return nil
}
