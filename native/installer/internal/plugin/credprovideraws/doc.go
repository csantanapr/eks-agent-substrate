// Package credprovideraws is the credprovider-aws plugin: egress credential
// injection from AWS Secrets Manager.
//
// An actor sends a placeholder header; the egress gateway asks the
// credprovider-aws-secrets-manager provider for the secret its EgressPolicy
// names, and the request leaves the cluster with the real value. The actor
// never holds the secret.
//
//   - Needs: the control plane install registers the provider with the
//     egress gateway ({"name":"secretsmanager.amazonaws.com","address":
//     "asm-credential-provider.ate-system.svc:50051"}), so run
//     --deploy-control-plane --plugins credprovider-aws first.
//   - AWS half (setup-aws's plugin_credprovider_aws.go): the provider's Pod
//     Identity role, which may read only this deployment's secrets under ate/
//     tagged ate.dev/injectable=true; one injectable probe secret and one
//     without the tag; the probe's ECR repository.
//   - Deploy: takes the provider from a release of its repository
//     (CREDPROVIDER_TAG, default v0.1.1): the multi-arch image on ghcr.io,
//     pinned by digest, and the manifests of the same tag. It builds
//     Substrate's e2e probe in Go and pushes it to ECR with an in-memory
//     token, applies the default-deny secret policy and the provider (mTLS,
//     only the egress gateway may call it), and makes two probe atespaces:
//     one the policy grants, one it does not.
//   - Verify: the allowed atespace gets the tagged secret injected, the
//     untagged secret and the unlisted atespace are refused, and no value
//     reaches an actor's environment or any log.
//
// It registers itself with plugin.Register from an init function; the
// installer imports it from plugins.go.
package credprovideraws
