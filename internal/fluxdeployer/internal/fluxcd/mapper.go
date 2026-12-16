package fluxcd

import (
	"fmt"
	"path"
	"strings"

	"github.com/distribution/reference"
	"github.com/konfidence-project/konfidence/api/v1alpha1"
	descv2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	helmaccess "ocm.software/open-component-model/bindings/go/helm/spec/access"
	helmv1 "ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
	ociaccess "ocm.software/open-component-model/bindings/go/oci/spec/access"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
)

type mapper struct {
	resource descv2.Resource
}

func (m mapper) ToHelm() (*HelmChartResource, error) {
	if m.resource.Type != "helmChart" {
		return nil, fmt.Errorf("type '%s' not parsable to HelmChartResource", m.resource.Type)
	}

	if m.resource.Access == nil {
		return nil, fmt.Errorf("resource %q has no access spec", m.resource.Name)
	}

	var oci ociaccessv1.OCIImage
	if ociaccess.Scheme.Convert(m.resource.Access, &oci) == nil {
		if err := oci.Validate(); err != nil {
			return nil, fmt.Errorf("invalid ociArtifact access spec: %w", err)
		}
		return helmChartResourceFromImageReference(m.resource, oci.ImageReference)
	}

	var helm helmv1.Helm
	if helmaccess.Scheme.Convert(m.resource.Access, &helm) == nil {
		if err := helm.Validate(); err != nil {
			return nil, fmt.Errorf("invalid helm access spec: %w", err)
		}
		return &HelmChartResource{
			Resource:   m.resource,
			Repository: helm.HelmRepository,
			ChartName:  helm.GetChartName(),
			Version:    helm.GetVersion(),
		}, nil
	}

	return nil, fmt.Errorf("access type %q not parsable to HelmChartResource (supported: helm, ociArtifact)", m.resource.Access.GetType())
}

func (m mapper) ToKustomize() (*KustomizeResource, error) {
	if m.resource.Type != "kustomize" {
		return nil, fmt.Errorf("type '%s' not parsable to KustomizeResource", m.resource.Type)
	}

	if m.resource.Access == nil {
		return nil, fmt.Errorf("resource %q has no access spec", m.resource.Name)
	}

	var oci ociaccessv1.OCIImage
	if err := ociaccess.Scheme.Convert(m.resource.Access, &oci); err != nil {
		return nil, fmt.Errorf("access type %q not parsable to KustomizeResource: %w", m.resource.Access.GetType(), err)
	}
	if err := oci.Validate(); err != nil {
		return nil, fmt.Errorf("invalid ociArtifact access spec: %w", err)
	}

	return kustomizeResourceFromImageReference(m.resource, oci.ImageReference)
}

func Map(resource descv2.Resource) mapper {
	return mapper{resource: resource}
}

func helmChartResourceFromImageReference(resource descv2.Resource, imageReference string) (*HelmChartResource, error) {
	bareRef, insecure := splitScheme(imageReference)
	ref, err := reference.Parse(bareRef)
	if err != nil {
		return nil, fmt.Errorf("unable to parse image reference: %w", err)
	}

	namedTaggedRef, ok := ref.(reference.NamedTagged)
	if !ok {
		return nil, fmt.Errorf("imageReference must be in format %q, got %q", "<repository-url>:<tag>", imageReference)
	}

	return &HelmChartResource{
		Resource:   resource,
		Repository: fmt.Sprintf("oci://%s/%s", reference.Domain(namedTaggedRef), path.Dir(reference.Path(namedTaggedRef))),
		ChartName:  path.Base(reference.Path(namedTaggedRef)),
		Version:    namedTaggedRef.Tag(),
		Insecure:   insecure,
	}, nil
}

func kustomizeResourceFromImageReference(resource descv2.Resource, imageReference string) (*KustomizeResource, error) {
	bareRef, insecure := splitScheme(imageReference)
	ref, err := reference.Parse(bareRef)
	if err != nil {
		return nil, fmt.Errorf("unable to parse image reference: %w", err)
	}

	namedTaggedRef, ok := ref.(reference.NamedTagged)
	if !ok {
		return nil, fmt.Errorf("imageReference must be in format %q, got %q", "<repository-url>:<tag>", imageReference)
	}

	return &KustomizeResource{
		Resource:   resource,
		Path:       "./",
		Tag:        namedTaggedRef.Tag(),
		Repository: fmt.Sprintf("oci://%s/%s", reference.Domain(namedTaggedRef), reference.Path(namedTaggedRef)),
		Insecure:   insecure,
	}, nil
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

// DescriptorFromDeployment is a convenience wrapper that returns the full OCM v2 descriptor
// from an ArtifactDeployment. Callers iterate the returned descriptor's Component.Resources
// to locate resources by type.
func DescriptorFromDeployment(deployment *v1alpha1.ArtifactDeployment) (descv2.Descriptor, error) {
	return v1alpha1.DescriptorFromComponent(deployment.Spec.Component)
}
