// Package helmvalues builds the values of Agent Substrate's Helm charts
// (substrate-podcert, substrate-atelet and substrate) for an install on EKS.
// They configure the charts as deploy/eks configures upstream's manifests,
// and as AteSetupArgs configures ate-setup: S3 for snapshots and microVM
// assets with EKS Pod Identity, RDS for PostgreSQL over TLS verify-full, the
// EKS AL2023 kubelet image credential provider, atelet on the sandbox node
// groups only, and, on Auto Mode with a system node group, the control plane
// pinned to it.
//
// The values hold names only, never a secret: the RDS connection strings go
// in the Secrets the substrate chart reads (PostgresOwnerSecret,
// PostgresReadWriteSecret) and the RDS CA in ServerCASecret.
//
// The charts come from csantanapr/substrate's helm-charts-mode3 branch: the
// charts of agent-substrate/substrate#4149 on the mode 3 fork, with
// atelet.affinity, atelet.variants and placement added, which EKS needs.
package helmvalues

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// The names the substrate chart reads its database inputs by. The Secrets
// live in Namespace.
const (
	PostgresOwnerSecret     = "substrate-postgres-owner"
	PostgresOwnerKey        = "ownerConnectionString"
	PostgresReadWriteSecret = "substrate-postgres-readwrite"
	PostgresReadWriteKey    = "readWriteConnectionString"
	// ServerCASecret holds the RDS CA bundle in ServerCAKey. The API server
	// mounts it at /run/postgres-server-ca, the path the connection strings'
	// sslrootcert names (controlplane's serverCAMount).
	ServerCASecret = "postgres-server-ca"
	ServerCAKey    = "server-ca.pem"
)

// Release names and namespaces. The substrate and substrate-atelet releases
// share Namespace, and the substrate release is named "substrate", so every
// object keeps the name ate-setup gives it: the EKS Pod Identity associations
// setup-aws makes for ate-system/ate-api-server and ate-system/atelet keep
// working.
const (
	Namespace        = "ate-system"
	PodcertNamespace = "podcertificate-controller-system"
	SubstrateRelease = "substrate"
	AteletRelease    = "substrate-atelet"
	PodcertRelease   = "substrate-podcert"
	CRDsRelease      = "substrate-crds"
)

// The EKS AL2023 kubelet's image credential provider, which atelet uses to
// pull actor images from ECR (deploy/eks).
const (
	EKSCredentialProviderConfig = "/etc/eks/image-credential-provider/config.json"
	EKSCredentialProviderBinDir = "/etc/eks/image-credential-provider"
)

// The Nitro sandbox class and the pool label of its nodes.
const (
	ClassNitro   = "nitro"
	PoolLabel    = "ate.dev/pool"
	IsoPoolValue = "isolated"
)

// The system node group's label and taint on Auto Mode, which
// --cordon-system-infra-components pins the control plane with.
const (
	SystemInfraKey   = "ate.dev/workloadType"
	SystemInfraValue = "ate-system-infra"
)

// Input is what the values depend on. The installer's controlplane.Options
// carry all of it.
type Input struct {
	Region                  string
	SnapBucket, AssetBucket string
	// SandboxClasses is the comma-separated class list (gvisor, microvm,
	// nitro).
	SandboxClasses string
	// ImageRepo is the release's image repository, such as
	// ghcr.io/csantanapr/substrate, and Tag its tag.
	ImageRepo, Tag string
	// Preview gates, extra credential providers (JSON objects with name and
	// address) and extra ingress SPIFFE IDs: the merged plugin needs.
	Preview             []string
	CredentialProviders []string
	IngressIDs          []string
	// CordonSystem pins the control plane to the system node group, as
	// --cordon-system-infra-components: an Auto Mode cluster with a system
	// node group and RDS.
	CordonSystem bool
	// Variants are more atelet DaemonSets, from the plugin needs: the nitro
	// class needs mode3-iso's, on the isolated nodes.
	Variants []Variant
}

// Variant is one atelet DaemonSet more (plugin.AteletVariant): atelet-<Name>
// on the nodes labeled ate.dev/pool=<Pool>, with the kubelet image credential
// provider binaries in BinDir and its config either ConfigYAML or the node's
// file ConfigPath.
type Variant struct {
	Name, Pool, BinDir, ConfigYAML, ConfigPath string
}

// AtenetClientID is the ingress client every install admits: `kubectl ate
// proxy`'s ServiceAccount (controlplane.AtenetClientID).
const AtenetClientID = "spiffe://cluster.local/ns/ate-system/sa/atenet-client"

// Values are the three charts' values. substrate-crds takes none.
type Values struct {
	Podcert, Atelet, Substrate map[string]any
}

type obj = map[string]any

// Build makes the values for in, or says what is missing.
func Build(in Input) (Values, error) {
	if in.Region == "" || in.SnapBucket == "" || in.AssetBucket == "" || in.ImageRepo == "" || in.Tag == "" {
		return Values{}, errors.New("region, snapshot bucket, asset bucket, image repository and tag are required")
	}
	classes := splitList(in.SandboxClasses)
	if len(classes) == 0 {
		return Values{}, errors.New("no sandbox class")
	}
	for _, c := range classes {
		if c != "gvisor" && c != "microvm" && c != ClassNitro {
			return Values{}, fmt.Errorf("sandbox class %q is not gvisor, microvm or nitro", c)
		}
	}
	if slices.Contains(classes, ClassNitro) && len(in.Variants) == 0 {
		return Values{}, errors.New("the nitro class needs an atelet variant on its nodes (the mode3-iso plugin's)")
	}
	image, err := imageValues(in.ImageRepo, in.Tag)
	if err != nil {
		return Values{}, err
	}
	preview := slices.Clone(in.Preview)
	if preview == nil {
		preview = []string{}
	}
	// The object-store plugin of both atelet and the API server: S3, with the
	// AWS SDK's default credential chain, which reads EKS Pod Identity.
	objectStore := obj{"extraEnv": []any{
		obj{"name": "ATE_STORAGE_BACKEND", "value": "s3"},
		obj{"name": "AWS_REGION", "value": in.Region},
	}}

	atelet := obj{
		// Worker pods run only on the gvisor and microvm node groups, which
		// are labeled ate.dev/pool, so atelet does too (deploy/eks).
		"affinity":                      poolAffinity("gvisor", "microvm"),
		"imageCredentialProviderConfig": EKSCredentialProviderConfig,
		"imageCredentialProviderBinDir": EKSCredentialProviderBinDir,
	}
	var variants []any
	for _, v := range in.Variants {
		if v.Name == "" || v.Pool == "" || v.BinDir == "" || (strings.TrimSpace(v.ConfigYAML) == "") == (v.ConfigPath == "") {
			return Values{}, fmt.Errorf("atelet variant %q needs a name, a pool, a bin directory and one config, inline or a node path", v.Name)
		}
		e := obj{"name": v.Name, "affinity": poolAffinity(v.Pool), "imageCredentialProviderBinDir": v.BinDir}
		if v.ConfigPath != "" {
			e["imageCredentialProviderConfig"] = v.ConfigPath
		} else {
			e["imageCredentialProviderConfigYAML"] = v.ConfigYAML
		}
		variants = append(variants, e)
	}
	if variants != nil {
		atelet["variants"] = variants
	}

	providers := []any{}
	for _, p := range in.CredentialProviders {
		var v obj
		if err := json.Unmarshal([]byte(p), &v); err != nil {
			return Values{}, fmt.Errorf("credential provider %s: %w", p, err)
		}
		if v["name"] == nil || v["address"] == nil {
			return Values{}, fmt.Errorf("credential provider %s needs a name and an address", p)
		}
		providers = append(providers, v)
	}
	substrate := obj{
		"preview":           preview,
		"atenetDataPlane":   "envoy", // ate-setup's default
		"image":             image,
		"objectStorePlugin": objectStore,
		"ateApi": obj{
			"snapshotLocation": "s3://" + in.SnapBucket + "/",
		},
		"postgres": obj{
			// RDS logins have passwords; the connection strings carry them.
			"clientCertificates":                 obj{"enabled": false},
			"ownerConnectionStringSecretRef":     obj{"name": PostgresOwnerSecret, "key": PostgresOwnerKey},
			"readWriteConnectionStringSecretRef": obj{"name": PostgresReadWriteSecret, "key": PostgresReadWriteKey},
		},
		"sandboxConfigs": obj{
			"gvisor": obj{"enabled": true},
			// The nitro class runs gVisor actors in the guest, so it needs
			// only the gvisor config.
			"microvm": obj{"enabled": slices.Contains(classes, "microvm"), "assetBucket": "s3://" + in.AssetBucket},
		},
		"atenetRouter": obj{
			"ingressAllowedSPIFFEIDs": append([]string{AtenetClientID}, in.IngressIDs...),
		},
		"atenetEgress": obj{"extraCredentialProviders": providers},
	}
	podcert := obj{"image": image}
	if in.CordonSystem {
		// The charts' top-level podLabels carry the label the topology
		// spread constraint selects by.
		for _, v := range []obj{substrate, podcert} {
			v["placement"] = systemPlacement()
			v["podLabels"] = obj{SystemInfraKey: SystemInfraValue}
		}
	}
	return Values{
		Podcert:   podcert,
		Atelet:    obj{"preview": preview, "image": image, "objectStorePlugin": objectStore, "atelet": atelet},
		Substrate: substrate,
	}, nil
}

// JSON is one chart's values as a values file: Helm reads JSON as YAML.
func JSON(v map[string]any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// imageValues splits repo into the charts' image.registry (the host) and
// image.repository (the path), as the charts require.
func imageValues(repo, tag string) (obj, error) {
	host, path, ok := strings.Cut(repo, "/")
	if !ok || host == "" || path == "" || !strings.ContainsAny(host, ".:") {
		return nil, fmt.Errorf("image repository %q is not <registry host>/<path>", repo)
	}
	return obj{"registry": host, "repository": path, "tag": tag}, nil
}

// poolAffinity is a required node affinity to nodes labeled ate.dev/pool with
// one of values.
func poolAffinity(values ...string) obj {
	vs := make([]any, len(values))
	for i, v := range values {
		vs[i] = v
	}
	return obj{"nodeAffinity": obj{"requiredDuringSchedulingIgnoredDuringExecution": obj{
		"nodeSelectorTerms": []any{obj{"matchExpressions": []any{
			obj{"key": PoolLabel, "operator": "In", "values": vs},
		}}},
	}}}
}

// systemPlacement is what --cordon-system-infra-components applies to the
// control plane Deployments.
func systemPlacement() obj {
	return obj{
		"nodeSelector": obj{SystemInfraKey: SystemInfraValue},
		"tolerations": []any{obj{
			"key": SystemInfraKey, "operator": "Equal", "value": SystemInfraValue, "effect": "NoSchedule",
		}},
		"topologySpreadConstraints": []any{obj{
			"maxSkew":           1,
			"topologyKey":       "kubernetes.io/hostname",
			"whenUnsatisfiable": "ScheduleAnyway",
			"labelSelector":     obj{"matchLabels": obj{SystemInfraKey: SystemInfraValue}},
			"matchLabelKeys":    []any{"app"},
		}},
	}
}

func splitList(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}
