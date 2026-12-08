// Package mode3iso is the mode3-iso plugin: mode 3 on EKS Auto Mode isolated
// sandboxes. As in mode 3, each worker Pod is a microVM that runs gVisor
// actors inside; here the microVM is RuntimeClass isolated-sandbox, which
// EKS Auto Mode provides, on nodes Auto Mode launches for those Pods. No
// node group and no Kata install is involved, and it stands alone: it
// needs an Auto Mode cluster, not the mode3 plugin. With
// NITRO_COMPUTE=node-group it runs on the nitro node group instead, and
// needs no Auto Mode (nodegroup.go); what follows is the default,
// NITRO_COMPUTE=auto-mode.
//
//   - Needs: mode 3's (mode3.Needs), the fork's release with the
//     NetworkWorkers gate, so choosing it alone installs the fork; with
//     mode3 too, the two are one release.
//   - Deploy: NodePool ate-isolated (a copy of general-purpose, labeled and
//     tainted) with NodeClass ate-isolated (a copy of its NodeClass that tags
//     the instances with the owner tag and TAGS), atelet-iso (a copy of
//     atelet for those Bottlerocket nodes), its own counter image (CounterTag)
//     built for the one architecture the NodePool allows, and the counter
//     pool counter-iso on RuntimeClass isolated-sandbox.
//   - Verify: every worker Pod runs under isolated-sandbox on an ate-isolated
//     node, the counter continues across a suspend and resume, and deleting
//     an actor tears its sandbox down in the guest.
//   - Remove: the pool and its counter image, atelet-iso and its ConfigMap,
//     then the NodePool, whose nodes Auto Mode drains and terminates; it
//     waits for them, then deletes the NodeClass. It is one Remove for
//     both NITRO_COMPUTE values (remove), but only auto-mode's deletes the
//     NodePool and NodeClass. plugin.Run records the NITRO_COMPUTE a deploy
//     runs with (FollowsNitroCompute), just before Deploy's first write
//     (Options.BeforeWrite), and runs Verify and Remove with it.
//
// It makes no AWS resources of its own (Auto Mode owns the nodes, and the
// counter repository is the deployment's), so it has no setup-aws half.
package mode3iso

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/csantanapr/eks-agent-substrate/native/installer/internal/awsx"
	"github.com/csantanapr/eks-agent-substrate/native/installer/internal/controlplane"
	"github.com/csantanapr/eks-agent-substrate/native/installer/internal/plugin"
	"github.com/csantanapr/eks-agent-substrate/native/installer/internal/plugin/mode3"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

// ID is the plugin ID.
const ID = "mode3-iso"

// Class is the sandbox class that installs the plugin: the AWS Nitro
// sandbox, chosen in Settings or with --sandbox-classes nitro.
const Class = "nitro"

// CounterTag is the tag of this plugin's counter image in the deployment's
// counter repository: its own, so Remove never deletes the image mode3
// (mode3.CounterTag) or the demo (the release tag) runs.
const CounterTag = ID + "-" + mode3.Tag

// The names of the plugin's objects.
const (
	RuntimeClass                = "isolated-sandbox"
	NodePoolName                = "ate-isolated"
	PoolLabel                   = "ate.dev/pool"
	PoolValue                   = "isolated"
	TaintKey                    = "ate.dev/sandboxClass"
	AteletName                  = "atelet-iso"
	VariantLabel                = "ate.dev/atelet-variant"
	CredentialProviderConfigMap = "atelet-iso-credential-provider"
	// nodePoolLabel is the label Auto Mode's Karpenter puts on the nodes of
	// a NodePool.
	nodePoolLabel = "karpenter.sh/nodepool"
)

var (
	//go:embed counter-iso.yaml
	poolManifest string
	//go:embed counter-iso-template.yaml
	templateManifest string
	//go:embed atelet-iso-credential-provider.yaml
	providerManifest []byte
)

// Iso is the mode 3 counter pool on isolated sandboxes.
var Iso = mode3.Counter{
	Plugin:    ID,
	Namespace: "ate-demo-counter-iso", Name: "counter-iso",
	Actor: "demo-iso", DeleteActor: "demo-iso-delete",
	RuntimeClass: RuntimeClass, NodeLabels: map[string]string{PoolLabel: PoolValue, nodePoolLabel: NodePoolName},
	Pool: poolManifest, Template: templateManifest,
}

func init() {
	plugin.Register(plugin.Plugin{
		ID:    ID,
		Title: "AWS Nitro sandbox (isolated-sandbox)",
		Summary: "The AWS Nitro sandbox class: each worker Pod an EKS Auto Mode isolated sandbox (RuntimeClass isolated-sandbox), " +
			"on nodes Auto Mode launches for them (NodePool ate-isolated); no Kata, no node group. Needs Auto Mode, or with " +
			"NITRO_COMPUTE=node-group the nitro node group of a Nitro Sandbox AMI instead. Installs Substrate from " +
			"csantanapr/substrate (" + mode3.Tag + ") and a counter pool that it checks.",
		// Chosen with the class in Settings, not on the Plugins screen.
		Class: Class,
		// Minutes as measured on sub-p15 (2026-11-15): 7m29s, the counter
		// image build and push included.
		Order: mode3.Order + 1, Minutes: 8, NeedsAutoMode: needsAutoMode, AutoModeOptional: nodeGroupMode,
		// Run records the NITRO_COMPUTE of a deploy, and checks and removes
		// with it.
		FollowsNitroCompute: true,
		Needs:               needs(),
		// One node for the two worker Pods, launched by Auto Mode: a
		// c6i.xlarge on-demand on sub-p15, $0.17 in us-west-2, plus the
		// $0.0204 Auto Mode fee. (With NITRO_COMPUTE=node-group the nodes
		// are the nitro node group's, priced with the cluster.)
		HourlyUSD: 0.19,
		Deploy:    deploy, Verify: verify, Remove: remove,
	})
}

// needs is mode 3's (the fork's release and the NetworkWorkers gate), plus
// the atelet variant a Helm-chart install renders in place of the copy of
// atelet deploy makes, one for each NITRO_COMPUTE: on Auto Mode's
// Bottlerocket nodes (AteletIso) and on the nitro node group's AL2023 nodes
// (AteletIsoNodeGroup, atelet's own credential provider).
func needs() plugin.Needs {
	n := mode3.Needs
	n.AteletVariants = []plugin.AteletVariant{
		{Name: IsoVariant, NitroCompute: plugin.NitroAutoMode, Pool: PoolValue,
			BinDir: BottlerocketProviderBinDir, ConfigYAML: ProviderConfig()},
		{Name: IsoVariant, NitroCompute: plugin.NitroNodeGroup, Pool: NitroPool,
			BinDir: AL2023ProviderBinDir, ConfigPath: AL2023ProviderConfig},
	}
	return n
}

// IsoVariant is the atelet variant's name: its DaemonSet is atelet-iso.
const IsoVariant = "iso"

// Where the kubelet image credential provider is: on Auto Mode's
// Bottlerocket nodes (binaries only; the config is the ConfigMap's), and on
// the EKS AL2023 nodes (deploy/eks's hostPaths).
const (
	BottlerocketProviderBinDir = "/usr/libexec/kubernetes/kubelet/plugins"
	AL2023ProviderBinDir       = "/etc/eks/image-credential-provider"
	AL2023ProviderConfig       = "/etc/eks/image-credential-provider/config.json"
)

// ProviderConfig is the config.yaml of ConfigMap atelet-iso-credential-provider.
func ProviderConfig() string {
	var cm struct {
		Data map[string]string `yaml:"data"`
	}
	if err := yaml.Unmarshal(providerManifest, &cm); err != nil {
		panic("atelet-iso-credential-provider.yaml: " + err.Error())
	}
	return cm.Data["config.yaml"]
}

// HelmReleaseAnnotation is the annotation Helm puts on every object of a
// release: its value is the release name.
const HelmReleaseAnnotation = "meta.helm.sh/release-name"

// helmRelease is the Helm release that owns DaemonSet name in ate-system, or
// "" for none or no such DaemonSet; tests replace it.
var helmRelease = func(ctx context.Context, o plugin.Options, name string) (string, error) {
	var out bytes.Buffer
	if err := plugin.Kubectl(ctx, io.Discard, o, nil, &out, "-n", "ate-system", "get", "ds", name,
		"--ignore-not-found", "-o", `jsonpath={.metadata.annotations.meta\.helm\.sh/release-name}`); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

// HelmIsoLine is printed when a Helm release renders atelet-iso.
const HelmIsoLine = AteletName + " is rendered by Helm release "

// deployAteletIso runs atelet on the nodes of where (the isolated or the
// nitro nodes). A control plane the Helm charts installed renders atelet-iso
// from this plugin's atelet variant for the NITRO_COMPUTE (needs), so there
// it only checks that the DaemonSet is there. Otherwise it applies config,
// when there is one, and the copy of atelet that transform makes.
func deployAteletIso(ctx context.Context, w io.Writer, o plugin.Options, where string, config []byte, transform func([]byte) ([]byte, error)) error {
	atelet, err := helmRelease(ctx, o, "atelet")
	if err != nil {
		return err
	}
	if atelet != "" {
		iso, err := helmRelease(ctx, o, AteletName)
		if err != nil {
			return err
		}
		if iso == "" {
			return fmt.Errorf("Helm release %s runs atelet but renders no %s; deploy the control plane again with --plugins %s, which adds its atelet variant", atelet, AteletName, ID)
		}
		fmt.Fprintln(w, HelmIsoLine+iso)
		return nil
	}
	fmt.Fprintln(w, AteletName+" on the "+where+" nodes")
	if config != nil {
		if err := plugin.Kubectl(ctx, w, o, config, nil, "apply", "-f", "-"); err != nil {
			return err
		}
	}
	var ds bytes.Buffer
	if err := plugin.Kubectl(ctx, w, o, nil, &ds, "-n", "ate-system", "get", "ds", "atelet", "-o", "json"); err != nil {
		return err
	}
	iso, err := transform(ds.Bytes())
	if err != nil {
		return err
	}
	return plugin.Kubectl(ctx, w, o, iso, nil, "apply", "-f", "-")
}

// needsAutoMode is why the plugin needs EKS Auto Mode (Plugin.NeedsAutoMode):
// the wizard offers it only there, and Run refuses its deploy and verify
// anywhere else, so Deploy and Verify do not check it again. With
// NITRO_COMPUTE=node-group (AutoModeOptional) it runs anywhere.
const needsAutoMode = "needs EKS Auto Mode: its isolated-sandbox RuntimeClass and NodePool come from Auto Mode (with NITRO_COMPUTE=node-group it runs on the nitro node group instead)"

// createdHere reports a cluster `setup-aws create cluster` made: its role
// carries the auto-mode-node-tags policy, which lets Auto Mode launch nodes
// of a NodeClass with the deployment's tags. On another cluster that would
// fail validation, so the NodeClass gets no tags there, as the StorageClass
// gets none. Tests replace it.
var createdHere = func(ctx context.Context, o plugin.Options) (bool, error) {
	c, err := awsx.New(ctx, o.Profile, o.Region)
	if err != nil {
		return false, err
	}
	cl, err := c.Describe(ctx, o.Cluster)
	if err != nil {
		return false, err
	}
	return cl.CreatedByInstaller(o.Region), nil
}

// nodeClassTries bounds the wait for NodeClass ate-isolated to be Ready, at
// mode3.Interval (2s): 3 minutes.
const nodeClassTries = 90

// waitNodeClass waits for NodeClass ate-isolated to be Ready: a NodeClass
// Auto Mode cannot validate launches no node, and the worker Pods would
// wait for one without saying why.
func waitNodeClass(ctx context.Context, w io.Writer, o plugin.Options) error {
	why := "no status yet"
	for i := 0; i < nodeClassTries; i++ {
		var out bytes.Buffer
		if err := plugin.Kubectl(ctx, io.Discard, o, nil, &out, "get", "nodeclass", NodePoolName, "-o", "json"); err != nil {
			return err
		}
		ok, msg, err := controlplane.NodeClassReady(out.Bytes())
		if err != nil {
			return err
		}
		if ok {
			fmt.Fprintln(w, "NodeClass "+NodePoolName+" is Ready")
			return nil
		}
		if msg != "" {
			why = msg
		}
		if err := sleep(ctx); err != nil {
			return err
		}
	}
	return fmt.Errorf("NodeClass %s is not Ready (%s); on a cluster setup-aws created, run `setup-aws create cluster` again: it gives the cluster role the auto-mode-node-tags policy tagged NodeClasses need", NodePoolName, why)
}

// NoNodeTagsLine is printed on a cluster setup-aws did not create.
const NoNodeTagsLine = "The cluster was not created by setup-aws, so its role may not let Auto Mode add tags: the isolated nodes get no deployment tags"

// How long to wait: Auto Mode launches the nodes while the worker Pods
// wait.
const (
	poolRollout   = "--timeout=10m"
	ateletRollout = "--timeout=5m"
)

// deploy runs only on Auto Mode, or with NITRO_COMPUTE=node-group, on the
// nitro node group (deployNodeGroup): plugin.Run refuses it elsewhere
// (NeedsAutoMode, AutoModeOptional).
func deploy(ctx context.Context, w io.Writer, o plugin.Options) error {
	tree, err := mode3.Tree(o, ID)
	if err != nil {
		return err
	}
	if nodeGroupMode(o) {
		return deployNodeGroup(ctx, w, o, tree)
	}
	var handler bytes.Buffer
	if err := plugin.Kubectl(ctx, w, o, nil, &handler, "get", "runtimeclass", RuntimeClass, "-o", "jsonpath={.handler}"); err != nil {
		return fmt.Errorf("this cluster has no RuntimeClass %s, which EKS Auto Mode adds: %w", RuntimeClass, err)
	}
	fmt.Fprintf(w, "RuntimeClass %s -> handler %s\n", RuntimeClass, handler.String())

	fmt.Fprintln(w, "NodePool "+NodePoolName+" (a copy of general-purpose, labeled and tainted) and its NodeClass (tagged)")
	var gp, src bytes.Buffer
	if err := plugin.Kubectl(ctx, w, o, nil, &gp, "get", "nodepool", "general-purpose", "-o", "json"); err != nil {
		return err
	}
	np, srcClass, err := NodePool(gp.Bytes())
	if err != nil {
		return err
	}
	if err := plugin.Kubectl(ctx, w, o, nil, &src, "get", "nodeclass", srcClass, "-o", "json"); err != nil {
		return err
	}
	tags, err := o.OwnerTags()
	if err != nil {
		return err
	}
	here, err := createdHere(ctx, o)
	if err != nil {
		return err
	}
	if !here {
		fmt.Fprintln(w, NoNodeTagsLine)
		tags = nil
	}
	nc, err := NodeClass(src.Bytes(), tags)
	if err != nil {
		return err
	}
	// The reads are done: plugin.Run records the plugin as pending now,
	// before the first write, so a refusal above leaves the record as it
	// was.
	if err := o.BeforeWrite(); err != nil {
		return err
	}
	// The NodeClass first: the NodePool names it.
	for _, m := range [][]byte{nc, np} {
		if err := plugin.Kubectl(ctx, w, o, m, nil, "apply", "-f", "-"); err != nil {
			return err
		}
	}
	// The counter image is built for the architecture of nodes that do not
	// exist yet: the one the applied NodePool lets Auto Mode launch.
	var applied bytes.Buffer
	if err := plugin.Kubectl(ctx, w, o, nil, &applied, "get", "nodepool", NodePoolName, "-o", "json"); err != nil {
		return err
	}
	arch, err := PoolArch(applied.Bytes())
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "NodePool %s launches %s nodes\n", NodePoolName, arch)
	if err := waitNodeClass(ctx, w, o); err != nil {
		return err
	}

	if err := deployAteletIso(ctx, w, o, "isolated", providerManifest, AteletIso); err != nil {
		return err
	}
	return deployPool(ctx, w, o, tree, Iso, arch)
}

// deployPool builds kubectl-ate and the counter image for arch, and
// deploys pool (Iso, or IsoNodeGroup) on the fork's pinned worker image.
func deployPool(ctx context.Context, w io.Writer, o plugin.Options, tree string, pool mode3.Counter, arch string) error {
	fmt.Fprintln(w, "Counter on mode 3, isolated sandboxes")
	do := mode3.DemoOptions(o)
	if _, err := mode3.Demo.KubectlAte(ctx, w, do, tree); err != nil {
		return err
	}
	counter, err := mode3.Demo.CounterImageFor(ctx, w, do, tree, arch, CounterTag)
	if err != nil {
		return err
	}
	worker, err := mode3.Demo.Pin(ctx, do, mode3.ImageRepo+"/ateworker-gvisor:"+mode3.Tag)
	if err != nil {
		return err
	}
	fmt.Fprintln(w, "Worker image "+worker+", counter image "+counter)
	// The worker Pods wait for their nodes (Auto Mode launches them); the
	// golden snapshot needs a worker and atelet-iso there first.
	waitNodes := func() error {
		if err := plugin.Kubectl(ctx, w, o, nil, nil, "-n", pool.Namespace, "rollout", "status", "deploy/"+pool.Name, poolRollout); err != nil {
			return err
		}
		return plugin.Kubectl(ctx, w, o, nil, nil, "-n", "ate-system", "rollout", "status", "ds/"+AteletName, ateletRollout)
	}
	return pool.Deploy(ctx, w, o, worker, counter, waitNodes)
}

// verify checks the counter pool of o's NITRO_COMPUTE (Counter.Verify):
// plugin.Run passes the one the plugin record holds, when it holds one.
func verify(ctx context.Context, w io.Writer, o plugin.Options) error {
	pool, err := iso(o)
	if err != nil {
		return err
	}
	return pool.Verify(ctx, w, o)
}

// nodesTries bounds the wait for Auto Mode to remove the NodePool's nodes,
// at mode3.Interval (2s): 10 minutes.
const nodesTries = 300

// deleteImage deletes a counter image tag from the deployment's repository;
// tests replace it.
var deleteImage = mode3.DeleteCounterImage

// remove takes away what deploy makes under o's NITRO_COMPUTE. plugin.Run
// passes the one the plugin record holds for mode3-iso, the one its deploy
// ran with, and the run's only when the record holds none (one an older
// installer wrote). Under either value it deletes the counter pool and its
// image tag, atelet-iso, the credential provider ConfigMap, and
// RuntimeClass isolated-sandbox when the installer made it and no Pod uses
// it (node-group's, removeRuntimeClass). Only under
// auto-mode does it delete NodePool ate-isolated with its NodeClass, as
// before NITRO_COMPUTE, where the cluster has both kinds (autoModeKinds: a
// cluster with its own Karpenter has no NodeClass kind); under node-group
// it leaves them (nodePoolLeft):
// node-group never makes them, and ones of that name may be another's.
// Under auto-mode on an Auto Mode cluster it reads no RuntimeClass, as
// before NITRO_COMPUTE: there it is Auto Mode's own.
func remove(ctx context.Context, w io.Writer, o plugin.Options) error {
	if err := Iso.Remove(ctx, w, o); err != nil {
		return err
	}
	// The pool's worker Pods are gone with its Namespace: its own tag only.
	if err := deleteImage(ctx, w, o, CounterTag); err != nil {
		return err
	}
	// A Helm release's atelet-iso goes with the release (or with a control
	// plane deploy without this plugin): deleting it here would only make
	// Helm's release drift.
	iso, err := helmRelease(ctx, o, AteletName)
	if err != nil {
		return err
	}
	if iso != "" {
		fmt.Fprintln(w, HelmIsoLine+iso+"; it goes with the release")
	} else {
		fmt.Fprintln(w, "Deleting "+AteletName+" and its credential provider config")
		if err := plugin.Kubectl(ctx, w, o, nil, nil, "-n", "ate-system", "delete", "daemonset", AteletName, "--ignore-not-found", "--wait=true"); err != nil {
			return err
		}
		if err := plugin.Kubectl(ctx, w, o, providerManifest, nil, "delete", "-f", "-", "--ignore-not-found"); err != nil {
			return err
		}
	}
	if nodeGroupMode(o) {
		if err := nodePoolLeft(ctx, w, o); err != nil {
			return err
		}
		return removeRuntimeClass(ctx, w, o)
	}
	kinds, err := autoModeKinds(ctx, w, o)
	if err != nil {
		return err
	}
	if kinds {
		fmt.Fprintln(w, "Deleting NodePool "+NodePoolName+"; Auto Mode drains and removes its nodes")
		if err := plugin.Kubectl(ctx, w, o, nil, nil, "delete", "nodepool", NodePoolName, "--ignore-not-found", "--wait=true", "--timeout=10m"); err != nil {
			return err
		}
		if err := waitNoNodes(ctx, w, o); err != nil {
			return err
		}
		// Its nodes are gone, so the NodeClass's finalizer lets it go.
		fmt.Fprintln(w, "Deleting NodeClass "+NodePoolName)
		if err := plugin.Kubectl(ctx, w, o, nil, nil, "delete", "nodeclass", NodePoolName, "--ignore-not-found", "--wait=true", "--timeout=5m"); err != nil {
			return err
		}
	}
	if o.AutoMode {
		return nil
	}
	return removeRuntimeClass(ctx, w, o)
}

// autoModeKinds reports both of Auto Mode's kinds, NodePool and NodeClass,
// on the cluster: auto-mode's Remove deletes NodePool and NodeClass
// ate-isolated only then. It reads the NodePool CRD, as before
// NITRO_COMPUTE. A cluster without it has neither kind, and an Auto Mode
// cluster has both. A cluster without Auto Mode that has it runs its own
// Karpenter (setup-aws's KARPENTER=on), with NodePools and no NodeClass
// kind, so only there is the NodeClass CRD read too. A failed read stops
// Remove.
func autoModeKinds(ctx context.Context, w io.Writer, o plugin.Options) (bool, error) {
	for _, crd := range []string{"nodepools.karpenter.sh", "nodeclasses.eks.amazonaws.com"} {
		var out bytes.Buffer
		if err := plugin.Kubectl(ctx, w, o, nil, &out, "get", "crd", crd, "--ignore-not-found", "-o", "name"); err != nil {
			return false, err
		}
		if strings.TrimSpace(out.String()) == "" {
			return false, nil
		}
		if o.AutoMode {
			return true, nil
		}
	}
	return true, nil
}

// NodePoolLeftLine ends the line node-group's Remove prints when NodePool
// or NodeClass ate-isolated is on the cluster.
const NodePoolLeftLine = "NITRO_COMPUTE=node-group never makes them, so it leaves them: a remove with NITRO_COMPUTE=auto-mode deletes the ones an Auto Mode deploy made"

// nodePoolLeft is node-group's Remove for NodePool and NodeClass
// ate-isolated: it deletes neither, and says which of them it leaves. It
// reads them only on a cluster with both of Auto Mode's kinds (one that runs
// its own Karpenter has NodePools and no NodeClass kind). A failed read stops
// Remove, as every read does, though nothing is deleted on what it answers.
func nodePoolLeft(ctx context.Context, w io.Writer, o plugin.Options) error {
	var crd bytes.Buffer
	if err := plugin.Kubectl(ctx, w, o, nil, &crd, "get", "crd", "nodepools.karpenter.sh", "nodeclasses.eks.amazonaws.com", "--ignore-not-found", "-o", "name"); err != nil {
		return err
	}
	if len(strings.Fields(crd.String())) < 2 {
		return nil
	}
	var objs bytes.Buffer
	if err := plugin.Kubectl(ctx, w, o, nil, &objs, "get", "nodepool,nodeclass", NodePoolName, "--ignore-not-found", "-o", "name"); err != nil {
		return err
	}
	if left := strings.Fields(objs.String()); len(left) > 0 {
		fmt.Fprintf(w, "Left as they are: %s. %s\n", strings.Join(left, ", "), NodePoolLeftLine)
	}
	return nil
}

// waitNoNodes waits until no node carries the NodePool's label.
func waitNoNodes(ctx context.Context, w io.Writer, o plugin.Options) error {
	var left string
	var err error
	for i := 0; i < nodesTries; i++ {
		var out bytes.Buffer
		if err = plugin.Kubectl(ctx, io.Discard, o, nil, &out, "get", "nodes", "-l", nodePoolLabel+"="+NodePoolName, "-o", "name"); err == nil {
			if left = strings.Join(strings.Fields(out.String()), ", "); left == "" {
				fmt.Fprintln(w, "No node of NodePool "+NodePoolName+" is left")
				return nil
			}
		}
		if i == 0 {
			fmt.Fprintln(w, "Waiting for Auto Mode to remove "+left)
		}
		if err := sleep(ctx); err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	return errors.New("nodes of NodePool " + NodePoolName + " are still there after 10 minutes: " + left)
}

func sleep(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(mode3.Interval):
		return nil
	}
}
