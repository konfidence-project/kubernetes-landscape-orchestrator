package fluxcd_test

import (
	"encoding/json"
	"testing"

	"github.com/konfidence-project/kubernetes-landscape-orchestrator/internal/fluxdeployer/internal/fluxcd"
	"github.com/stretchr/testify/require"
	descv2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

const (
	helmChartType   = "helmChart"
	kustomizeType   = "kustomize"
	podinfoHelmName = "podinfo-helm"
)

// rawAccess constructs an *ocmruntime.Raw from a JSON object map.
// The map must include a "type" key (e.g. "ociArtifact" or "helm").
func rawAccess(t *testing.T, obj map[string]interface{}) *ocmruntime.Raw {
	t.Helper()
	data, err := json.Marshal(obj)
	require.NoError(t, err)

	typeStr, _ := obj["type"].(string)
	typ, err := ocmruntime.TypeFromString(typeStr)
	require.NoError(t, err)

	return &ocmruntime.Raw{Type: typ, Data: data}
}

func TestToHelm_OCIArtifact(t *testing.T) {
	res := descv2.Resource{
		ElementMeta: descv2.ElementMeta{Name: podinfoHelmName},
		Type:        helmChartType,
		Access: rawAccess(t, map[string]interface{}{
			"type":           "ociArtifact",
			"imageReference": "host.docker.internal:5000/helm-charts/podinfo:6.9.1",
		}),
	}

	h, err := fluxcd.Map(res).ToHelm()
	require.NoError(t, err)

	require.Equal(t, "oci://host.docker.internal:5000/helm-charts", h.Repository)
	require.Equal(t, "podinfo", h.ChartName)
	require.Equal(t, "6.9.1", h.Version)
}

func TestToHelm_HelmRepository(t *testing.T) {
	res := descv2.Resource{
		ElementMeta: descv2.ElementMeta{Name: podinfoHelmName},
		Type:        helmChartType,
		Access: rawAccess(t, map[string]interface{}{
			"type":           "helm",
			"helmChart":      "podinfo:6.9.1",
			"helmRepository": "https://stefanprodan.github.io/podinfo",
		}),
	}

	h, err := fluxcd.Map(res).ToHelm()
	require.NoError(t, err)

	require.Equal(t, "https://stefanprodan.github.io/podinfo", h.Repository)
	require.Equal(t, "podinfo", h.ChartName)
	require.Equal(t, "6.9.1", h.Version)
}

func TestToHelm_HelmRepository_SeparateFields(t *testing.T) {
	res := descv2.Resource{
		ElementMeta: descv2.ElementMeta{Name: podinfoHelmName},
		Type:        helmChartType,
		Access: rawAccess(t, map[string]interface{}{
			"type":           "helm",
			"helmChart":      "podinfo",
			"version":        "6.9.1",
			"helmRepository": "https://repo",
		}),
	}

	h, err := fluxcd.Map(res).ToHelm()
	require.NoError(t, err)

	require.Equal(t, "podinfo", h.ChartName)
	require.Equal(t, "6.9.1", h.Version)
}

func TestToHelm_InvalidType(t *testing.T) {
	res := descv2.Resource{Type: kustomizeType}

	_, err := fluxcd.Map(res).ToHelm()
	require.Error(t, err)
}

func TestToHelm_InvalidOCIReference(t *testing.T) {
	res := descv2.Resource{
		Type: helmChartType,
		Access: rawAccess(t, map[string]interface{}{
			"type":           "ociArtifact",
			"imageReference": "not-a-valid-ref",
		}),
	}

	_, err := fluxcd.Map(res).ToHelm()
	require.Error(t, err)
}

func TestToHelm_OCIArtifact_HTTPSchemeStrippedInsecure(t *testing.T) {
	res := descv2.Resource{
		Type: helmChartType,
		Access: rawAccess(t, map[string]interface{}{
			"type":           "ociArtifact",
			"imageReference": "http://kind-registry:5000/example-app/interviews-chart:0.1.0",
		}),
	}

	h, err := fluxcd.Map(res).ToHelm()
	require.NoError(t, err)

	require.Equal(t, "oci://kind-registry:5000/example-app", h.Repository)
	require.Equal(t, "interviews-chart", h.ChartName)
	require.Equal(t, "0.1.0", h.Version)
	require.True(t, h.Insecure)
}

func TestToKustomize_OCIArtifact_HTTPSchemeStrippedInsecure(t *testing.T) {
	res := descv2.Resource{
		Type: kustomizeType,
		Access: rawAccess(t, map[string]interface{}{
			"type":           "ociArtifact",
			"imageReference": "http://kind-registry:5000/example-app/candidates-kustomization:v0.1.0",
		}),
	}

	k, err := fluxcd.Map(res).ToKustomize()
	require.NoError(t, err)

	require.Equal(t, "oci://kind-registry:5000/example-app/candidates-kustomization", k.Repository)
	require.Equal(t, "v0.1.0", k.Tag)
	require.True(t, k.Insecure)
}

func TestToKustomize_OCIArtifact_HTTPSSchemeSecure(t *testing.T) {
	res := descv2.Resource{
		Type: kustomizeType,
		Access: rawAccess(t, map[string]interface{}{
			"type":           "ociArtifact",
			"imageReference": "https://registry.example.com/app/kustomize:v1",
		}),
	}

	k, err := fluxcd.Map(res).ToKustomize()
	require.NoError(t, err)

	require.Equal(t, "oci://registry.example.com/app/kustomize", k.Repository)
	require.False(t, k.Insecure)
}

func TestToKustomize_OCIArtifact(t *testing.T) {
	res := descv2.Resource{
		ElementMeta: descv2.ElementMeta{Name: "podinfo-kustomize"},
		Type:        kustomizeType,
		Access: rawAccess(t, map[string]interface{}{
			"type":           "ociArtifact",
			"imageReference": "demo.goharbor.io/kden-test/kustomize/podinfo:v0.1.0",
		}),
	}

	k, err := fluxcd.Map(res).ToKustomize()
	require.NoError(t, err)

	require.Equal(t, "./", k.Path)
	require.Equal(t, "v0.1.0", k.Tag)
	require.Equal(t, "oci://demo.goharbor.io/kden-test/kustomize/podinfo", k.Repository)
}

func TestToKustomize_InvalidType(t *testing.T) {
	res := descv2.Resource{Type: helmChartType}

	_, err := fluxcd.Map(res).ToKustomize()
	require.Error(t, err)
}

func TestToKustomize_InvalidOCIReference(t *testing.T) {
	res := descv2.Resource{
		Type: kustomizeType,
		Access: rawAccess(t, map[string]interface{}{
			"type":           "ociArtifact",
			"imageReference": "invalid-ref",
		}),
	}

	_, err := fluxcd.Map(res).ToKustomize()
	require.Error(t, err)
}
