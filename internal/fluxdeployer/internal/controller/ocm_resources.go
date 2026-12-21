package controller

import (
	"fmt"

	konfidencev1alpha1 "github.com/konfidence-project/konfidence/api/v1alpha1"
	"github.com/konfidence-project/konfidence/pkg/ocm/descriptor"
	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
)

// resourcesOfType returns the resources of one OCM type from the component descriptor of an ArtifactDeployment.
// The descriptor is complete, so it also lists the Konfidence manifests and the resources of other deployers.
func resourcesOfType(component konfidencev1alpha1.OCMComponent, resourceType string) ([]descruntime.Resource, error) {
	desc, err := descriptor.FromComponent(component)
	if err != nil {
		return nil, fmt.Errorf("failed to read the component descriptor: %w", err)
	}

	var matches []descruntime.Resource
	for _, resource := range desc.Component.Resources {
		if resource.Type == resourceType {
			matches = append(matches, resource)
		}
	}
	return matches, nil
}
