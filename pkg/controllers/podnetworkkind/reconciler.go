/*
Copyright (c) 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package podnetworkkind

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/multi-network-api/apis/v1alpha1"
	v1alpha1client "sigs.k8s.io/multi-network-api/pkg/client/clientset/versioned/typed/apis/v1alpha1"
	v1alpha1networkkindlisters "sigs.k8s.io/multi-network-api/pkg/client/listers/apis/v1alpha1"
	"sigs.k8s.io/multi-network/pkg/ruleswatcher"
)

// PodNetworkKindInUseAnnotation is set on a PodNetworkKind while pod network objects belonging to it
// exist in the cluster. The deletion of a PodNetworkKind having this annotation is rejected by the
// ValidatingAdmissionPolicy deployed with the controller.
const PodNetworkKindInUseAnnotation = "multinetwork.networking.x-k8s.io/in-use"

// defaultPodNetworkSyncTimeout is the default time a reconciliation waits for the pod network objects to be synced.
const defaultPodNetworkSyncTimeout = 5 * time.Second

// PodNetworkKindReconciler reconciles PodNetworkKind resources to ensure their implementation types exist and are ready,
// and marks them as in use while pod network objects belonging to them exist.
type PodNetworkKindReconciler struct {
	customResourceDefinitionIndexer cache.Indexer
	podNetworkKindIndexer           cache.Indexer
	podNetworkKindLister            v1alpha1networkkindlisters.PodNetworkKindLister
	podNetworkKindClient            v1alpha1client.PodNetworkKindInterface
	ruleWatcher                     *ruleswatcher.Watcher
	clientset                       clientset.Interface
	podNetworkWatcher               *podNetworkWatcher
	// podNetworkSyncTimeout is the maximum time a reconciliation waits for the pod network objects to be synced.
	podNetworkSyncTimeout time.Duration
}

// NewPodNetworkKindReconciler creates a new PodNetworkKindReconciler.
func NewPodNetworkKindReconciler(
	customResourceDefinitionIndexer cache.Indexer,
	podNetworkKindIndexer cache.Indexer,
	podNetworkKindLister v1alpha1networkkindlisters.PodNetworkKindLister,
	podNetworkKindClient v1alpha1client.PodNetworkKindInterface,
	ruleWatcher *ruleswatcher.Watcher,
	clientset clientset.Interface,
	podNetworkWatcher *podNetworkWatcher,
) *PodNetworkKindReconciler {
	return &PodNetworkKindReconciler{
		customResourceDefinitionIndexer: customResourceDefinitionIndexer,
		podNetworkKindIndexer:           podNetworkKindIndexer,
		podNetworkKindLister:            podNetworkKindLister,
		podNetworkKindClient:            podNetworkKindClient,
		ruleWatcher:                     ruleWatcher,
		clientset:                       clientset,
		podNetworkWatcher:               podNetworkWatcher,
		podNetworkSyncTimeout:           defaultPodNetworkSyncTimeout,
	}
}

// Reconcile updates the ImplementationTypeReady condition of the specified PodNetworkKind and
// manages its in-use annotation.
func (pnkr *PodNetworkKindReconciler) Reconcile(ctx context.Context, podNetworkKindName string) error {
	pnk, err := pnkr.podNetworkKindLister.Get(podNetworkKindName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// PodNetworkKind not found, stop watching resources related to it.
			pnkr.podNetworkWatcher.Unwatch(podNetworkKindName)
			return nil
		}
		return fmt.Errorf("failed to get PodNetworkKind: %w", err)
	}

	podNetworkKind := pnk.DeepCopy()

	gvr, err := pnkr.getGroupVersionResource(podNetworkKind.Spec.ImplementationType)
	if err != nil {
		return fmt.Errorf("failed to find resource for implementation type: %w", err)
	}

	conflict, err := pnkr.hasTypeConflict(podNetworkKind)
	if err != nil {
		return fmt.Errorf("failed to check for type conflict: %w", err)
	}

	if pnkr.setImplementationTypeReadyCondition(podNetworkKind, gvr, conflict) {
		_, err := pnkr.podNetworkKindClient.UpdateStatus(ctx, podNetworkKind, metav1.UpdateOptions{})
		if err != nil {
			return fmt.Errorf("failed to update PodNetworkKind status: %w", err)
		}
	}

	inUse := false
	if isReady(podNetworkKind) {
		// The check is retried later if the pod network objects are not synced in time.
		syncCtx, cancel := context.WithTimeout(ctx, pnkr.podNetworkSyncTimeout)
		defer cancel()

		podNetworkLister, err := pnkr.podNetworkWatcher.Watch(syncCtx, podNetworkKindName, *gvr)
		if err != nil {
			return fmt.Errorf("failed to watch pod networks: %w", err)
		}

		podNetworks, err := podNetworkLister.List(labels.Everything())
		if err != nil {
			return fmt.Errorf("failed to list pod networks: %w", err)
		}

		inUse = len(podNetworks) > 0
	} else {
		pnkr.podNetworkWatcher.Unwatch(podNetworkKindName)
	}

	return pnkr.setInUseAnnotation(ctx, podNetworkKind, inUse)
}

// setInUseAnnotation sets the in-use annotation on the PodNetworkKind if it is in use, or removes it otherwise.
func (pnkr *PodNetworkKindReconciler) setInUseAnnotation(ctx context.Context, podNetworkKind *v1alpha1.PodNetworkKind, inUse bool) error {
	if _, annotated := podNetworkKind.Annotations[PodNetworkKindInUseAnnotation]; annotated == inUse {
		return nil
	}

	// A patch is used so that only the annotation is modified, whatever the version of the PodNetworkKind.
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:null}}}`, PodNetworkKindInUseAnnotation)
	if inUse {
		patch = fmt.Sprintf(`{"metadata":{"annotations":{%q:"true"}}}`, PodNetworkKindInUseAnnotation)
	}

	_, err := pnkr.podNetworkKindClient.Patch(ctx, podNetworkKind.Name, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("failed to patch PodNetworkKind: %w", err)
	}

	return nil
}

// getGroupVersionResource returns the resource serving the GroupKind, or nil if the resource type does not exist
// or has no served version. It checks CRDs first, then falls back to discovery for built-in resources.
func (pnkr *PodNetworkKindReconciler) getGroupVersionResource(groupKind metav1.GroupKind) (*schema.GroupVersionResource, error) {
	objs, err := pnkr.customResourceDefinitionIndexer.ByIndex(groupKindCustomResourceDefinitionIndex, groupKind.String())
	if err != nil {
		return nil, fmt.Errorf("failed to get CustomResourceDefinition: %w", err)
	}

	// In Kubernetes, apiextensions-apiserver enforces Group/Kind uniqueness across CRDs,
	// so more than one CRD matching the same GroupKind should be impossible in practice.
	if len(objs) > 1 {
		return nil, fmt.Errorf("multiple CustomResourceDefinitions found for GroupKind %s", groupKind.String())
	}

	if len(objs) == 1 {
		crd, ok := objs[0].(*apiextensionsv1.CustomResourceDefinition)
		if !ok {
			return nil, fmt.Errorf("unexpected type for CustomResourceDefinition: %T", objs[0])
		}
		for _, version := range crd.Spec.Versions {
			if version.Served {
				return &schema.GroupVersionResource{Group: groupKind.Group, Version: version.Name, Resource: crd.Spec.Names.Plural}, nil
			}
		}
		return nil, nil
	}

	// Fall back to discovery for built-in resources as CRDs were not found.
	if pnkr.clientset == nil || pnkr.clientset.Discovery() == nil {
		return nil, nil
	}

	// Discover built-in resources using the API server's discovery mechanism.
	_, resourceLists, err := pnkr.clientset.Discovery().ServerGroupsAndResources()
	if err != nil {
		if !discovery.IsGroupDiscoveryFailedError(err) {
			return nil, fmt.Errorf("failed to discover server resources: %w", err)
		}
		var discoveryErr *discovery.ErrGroupDiscoveryFailed
		if errors.As(err, &discoveryErr) {
			for gv, groupErr := range discoveryErr.Groups {
				if gv.Group == groupKind.Group {
					return nil, fmt.Errorf("failed to discover resources for group %q: %w", groupKind.Group, groupErr)
				}
			}
		}
	}

	// Iterate over the discovered resource lists to find a matching GroupKind.
	for _, rl := range resourceLists {
		gv, err := schema.ParseGroupVersion(rl.GroupVersion)
		if err != nil {
			continue
		}
		if gv.Group != groupKind.Group {
			continue
		}
		for _, r := range rl.APIResources {
			// Subresources (e.g. pods/status) share the kind of their parent resource.
			if r.Kind == groupKind.Kind && !strings.Contains(r.Name, "/") {
				return &schema.GroupVersionResource{Group: gv.Group, Version: gv.Version, Resource: r.Name}, nil
			}
		}
	}

	return nil, nil
}

// setImplementationTypeReadyCondition updates the ImplementationTypeReady condition of
// the PodNetworkKind based on whether the resource type was found (gvr is not nil), if the
// controller has the permissions to access the resources and if there is a type conflict.
func (pnkr *PodNetworkKindReconciler) setImplementationTypeReadyCondition(podNetworkKind *v1alpha1.PodNetworkKind, gvr *schema.GroupVersionResource, conflict bool) bool {
	status := metav1.ConditionTrue
	reason := v1alpha1.PodNetworkKindReasonCompliant
	message := ""

	switch {
	case gvr == nil:
		status = metav1.ConditionFalse
		reason = v1alpha1.PodNetworkKindReasonResourceTypeNotFound
		message = "Resource Type not found"
	// The pod network objects are listed and watched to manage the in-use annotation.
	case !pnkr.ruleWatcher.HasPermission("list", gvr.Group, gvr.Resource) ||
		!pnkr.ruleWatcher.HasPermission("watch", gvr.Group, gvr.Resource):
		status = metav1.ConditionFalse
		reason = v1alpha1.PodNetworkKindReasonMissingRBAC
		message = "Insufficient permissions to access the Resources"
	case conflict:
		status = metav1.ConditionFalse
		reason = v1alpha1.PodNetworkKindReasonTypeConflict
		message = "Another PodNetworkKind already references the same ImplementationType"
	}

	return meta.SetStatusCondition(&podNetworkKind.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.PodNetworkKindConditionImplementationTypeReady,
		Status:             status,
		ObservedGeneration: podNetworkKind.Generation,
		Reason:             reason,
		Message:            message,
	})
}

// hasTypeConflict checks if there is another PodNetworkKind that references
// the same ImplementationType and was created before or at the same time as
// the given PodNetworkKind.
func (pnkr *PodNetworkKindReconciler) hasTypeConflict(podNetworkKind *v1alpha1.PodNetworkKind) (bool, error) {
	objs, err := pnkr.podNetworkKindIndexer.ByIndex(
		implementationTypePodNetworkKindIndex,
		podNetworkKind.Spec.ImplementationType.String(),
	)
	if err != nil {
		return false, fmt.Errorf("failed to get PodNetworkKinds by implementationType: %w", err)
	}

	for _, obj := range objs {
		other, ok := obj.(*v1alpha1.PodNetworkKind)
		if !ok {
			continue
		}
		if other.Name == podNetworkKind.Name {
			continue
		}

		if other.CreationTimestamp.Before(&podNetworkKind.CreationTimestamp) ||
			other.CreationTimestamp.Equal(&podNetworkKind.CreationTimestamp) {
			return true, nil
		}
	}

	return false, nil
}

// isReady returns true if the implementation type of the PodNetworkKind is ready.
func isReady(podNetworkKind *v1alpha1.PodNetworkKind) bool {
	return meta.IsStatusConditionTrue(podNetworkKind.Status.Conditions, v1alpha1.PodNetworkKindConditionImplementationTypeReady)
}
