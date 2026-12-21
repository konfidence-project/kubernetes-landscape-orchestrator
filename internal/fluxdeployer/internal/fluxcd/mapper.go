package fluxcd

import (
	"fmt"
	"path"
	"strings"

	"github.com/distribution/reference"
	"k8s.io/apimachinery/pkg/util/json"
	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
)

type mapper struct {
	resource descruntime.Resource
}

// access returns the access specification of the resource as JSON.
func (m mapper) access() ([]byte, error) {
	return json.Marshal(m.resource.Access)
}

func (m mapper) ToHelm() (*HelmChartResource, error) {
	if m.resource.Type != "helmChart" {
		return nil, fmt.Errorf("type '%s' not parsable to HelmChartResource", m.resource.Type)
	}

	access, err := m.access()
	if err != nil {
		return nil, fmt.Errorf("unable to read access of resource: %w", err)
	}

	var accessType struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(access, &accessType); err != nil {
		return nil, fmt.Errorf("unable to unmarshal content to accessType wrapper: %w", err)
	}

	switch accessType.Type {
	case "helm":
		var helmContent struct {
			Type           string `json:"type"`
			HelmRepository string `json:"helmRepository"`
			HelmChart      string `json:"helmChart"`
			Version        string `json:"version"`
		}

		if err := json.Unmarshal(access, &helmContent); err != nil {
			return nil, fmt.Errorf("unable to unmarshal content to HelmChartResource: %w", err)
		}

		helmChartResource := &HelmChartResource{
			Repository: helmContent.HelmRepository,
		}

		if strings.Contains(helmContent.HelmChart, ":") {
			parts := strings.Split(helmContent.HelmChart, ":")
			helmChartResource.ChartName = parts[0]
			helmChartResource.Version = parts[1]
		} else {
			helmChartResource.ChartName = helmContent.HelmChart
			helmChartResource.Version = helmContent.Version
		}

		return helmChartResource, nil
	case "ociArtifact":
		var ociContent struct {
			Type           string `json:"type"`
			ImageReference string `json:"imageReference"`
		}

		if err := json.Unmarshal(access, &ociContent); err != nil {
			return nil, fmt.Errorf("unable to unmarshal content to HelmChartResource: %w", err)
		}

		bareRef, insecure := splitScheme(ociContent.ImageReference)
		ref, err := reference.Parse(bareRef)
		if err != nil {
			return nil, fmt.Errorf("unable to parse kustomizeImage reference: %w", err)
		}

		namedTaggedRef, ok := ref.(reference.NamedTagged)
		if !ok {
			return nil, fmt.Errorf("imageReference must be in format %q, got %q", "<repository-url>:<tag>", ociContent.ImageReference)
		}

		return &HelmChartResource{
			Repository: fmt.Sprintf("oci://%s/%s", reference.Domain(namedTaggedRef), path.Dir(reference.Path(namedTaggedRef))),
			ChartName:  path.Base(reference.Path(namedTaggedRef)),
			Version:    namedTaggedRef.Tag(),
			Insecure:   insecure,
		}, nil
	default:
		return nil, fmt.Errorf("access type '%s' not parsable to HelmChartResource (supported: helm, ociArtifact)", accessType.Type)
	}
}

func (m mapper) ToKustomize() (*KustomizeResource, error) {
	if m.resource.Type != "kustomize" {
		return nil, fmt.Errorf("type '%s' not parsable to KustomizeResource", m.resource.Type)
	}

	access, err := m.access()
	if err != nil {
		return nil, fmt.Errorf("unable to read access of resource: %w", err)
	}

	var kustomizeContent struct {
		Type           string `json:"type"`
		ImageReference string `json:"imageReference"`
	}
	if err := json.Unmarshal(access, &kustomizeContent); err != nil {
		return nil, fmt.Errorf("unable to unmarshal content to KustomizeResource: %w", err)
	}

	if kustomizeContent.Type != "ociArtifact" {
		return nil, fmt.Errorf("type '%s' not parsable to KustomizeResource", kustomizeContent.Type)
	}

	bareRef, insecure := splitScheme(kustomizeContent.ImageReference)
	ref, err := reference.Parse(bareRef)
	if err != nil {
		return nil, fmt.Errorf("unable to parse kustomizeImage reference: %w", err)
	}

	namedTaggedRef, ok := ref.(reference.NamedTagged)
	if !ok {
		return nil, fmt.Errorf("imageReference must be in format %q, got %q", "<repository-url>:<tag>", kustomizeContent.ImageReference)
	}

	kustomizeResource := &KustomizeResource{
		Path:       "./", // TODO use path from OCM (custom access type?)
		Tag:        namedTaggedRef.Tag(),
		Repository: fmt.Sprintf("oci://%s/%s", reference.Domain(namedTaggedRef), reference.Path(namedTaggedRef)),
		Insecure:   insecure,
	}

	return kustomizeResource, nil
}

func Map(resource descruntime.Resource) mapper {
	return mapper{resource: resource}
}

// splitScheme strips an optional http:// or https:// scheme from an OCM
// imageReference. OCM records the scheme when a resource was pushed to a
// plain-HTTP registry (kden opts into plain HTTP via the ref scheme); a bare
// http:// therefore also signals an insecure registry. distribution/reference
// rejects a scheme and Flux wants the bare host, so strip it here.
func splitScheme(imageReference string) (bare string, insecure bool) {
	switch {
	case strings.HasPrefix(imageReference, "http://"):
		return strings.TrimPrefix(imageReference, "http://"), true
	case strings.HasPrefix(imageReference, "https://"):
		return strings.TrimPrefix(imageReference, "https://"), false
	default:
		return imageReference, false
	}
}
