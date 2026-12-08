package credprovideraws

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// The provider is a release of the credprovider-aws-secrets-manager fork: its
// multi-arch image is on GHCR and its manifests are in the repository at the
// same tag, so image and manifests come from one release.
const (
	SourceRepo = "https://github.com/csantanapr/credprovider-aws-secrets-manager.git"
	// ProviderRepo is the image repository of the fork's releases.
	ProviderRepo = "ghcr.io/csantanapr/credprovider-aws-secrets-manager/asm-credential-provider"
	// Tag is the default release; Digest is its image index, read from GHCR,
	// and Commit is the commit its tag points to. The default needs no
	// registry call.
	Tag    = "v0.1.1"
	Digest = "sha256:4d033f68d94e4b07d05a00c605519fab9987e006db035a2b64b1a96bf6dea9e2"
	Commit = "a7f156448f3ba426ecf3388644b49d2dba227a7d"
)

// release is the provider release to install: its tag, its image pinned by
// digest, and the commit its tag must point to ("" for a tag that is not the
// default, whose commit is not known beforehand).
type release struct{ tag, image, commit string }

// providerRelease is the release for CREDPROVIDER_TAG as lookup reads it:
// the pinned default when it is empty or Tag, otherwise that tag's image
// resolved to a digest now. A malformed tag, or one with no published image,
// is refused, naming CREDPROVIDER_TAG but not its value. It runs before any
// AWS or kubectl call (check, and the start of Deploy).
func providerRelease(ctx context.Context, lookup func(string) (string, bool)) (release, error) {
	tag, _ := lookup("CREDPROVIDER_TAG")
	if tag == "" || tag == Tag {
		return release{Tag, ProviderRepo + ":" + Tag + "@" + Digest, Commit}, nil
	}
	if _, err := name.NewTag(ProviderRepo+":"+tag, name.StrictValidation); err != nil {
		return release{}, errors.New("CREDPROVIDER_TAG is not a valid image tag")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	img, err := pinRelease(ctx, ProviderRepo+":"+tag)
	if err != nil {
		var te *transport.Error
		if errors.As(err, &te) && te.StatusCode == http.StatusNotFound {
			return release{}, errors.New("CREDPROVIDER_TAG names no published asm-credential-provider image: use a release tag of github.com/csantanapr/credprovider-aws-secrets-manager")
		}
		return release{}, errors.New("CREDPROVIDER_TAG: could not resolve the asm-credential-provider image to a digest (registry unreachable or refused)")
	}
	return release{tag, img, ""}, nil
}

// checkSettings is the plugin's Check: CREDPROVIDER_TAG, as Deploy reads it.
func checkSettings(lookup func(string) (string, bool)) error {
	_, err := providerRelease(context.Background(), lookup)
	return err
}
