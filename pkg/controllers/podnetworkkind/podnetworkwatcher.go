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
	"fmt"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"
)

// podNetworkWatcher watches the pod network objects of PodNetworkKinds.
// The resource types are implementation-defined, so one watch is run per PodNetworkKind.
type podNetworkWatcher struct {
	metadataClient metadata.Interface
	// onChange is called with the name of a PodNetworkKind when one of its pod network objects
	// is created or deleted.
	onChange func(podNetworkKindName string)

	mu sync.Mutex
	// watches maps the name of a PodNetworkKind to the watch of its pod network objects.
	watches map[string]*podNetworkWatch
}

type podNetworkWatch struct {
	resource schema.GroupVersionResource
	informer informers.GenericInformer
	stop     chan struct{}
}

// newPodNetworkWatcher creates a new podNetworkWatcher.
func newPodNetworkWatcher(metadataClient metadata.Interface, onChange func(podNetworkKindName string)) *podNetworkWatcher {
	return &podNetworkWatcher{
		metadataClient: metadataClient,
		onChange:       onChange,
		watches:        map[string]*podNetworkWatch{},
	}
}

// Watch watches the objects of the resource as the pod network objects of the PodNetworkKind, so onChange
// is called when one is created or deleted, and returns their lister once they are synced.
// An error is returned if the objects are not synced before ctx is done (e.g. the permissions to list
// and watch them are missing), the watch is kept so a later call can succeed.
func (pnw *podNetworkWatcher) Watch(ctx context.Context, podNetworkKindName string, resource schema.GroupVersionResource) (cache.GenericLister, error) {
	informer, err := pnw.informerFor(podNetworkKindName, resource)
	if err != nil {
		return nil, err
	}

	// The wait is done on every call, as the watch may have been started by a previous call which timed out.
	// The lock is not held while waiting, so that a resource which cannot be synced does not block the others.
	if !cache.WaitForCacheSync(ctx.Done(), informer.Informer().HasSynced) {
		return nil, fmt.Errorf("failed to wait for %s to be synced", resource.GroupResource())
	}

	return informer.Lister(), nil
}

// informerFor returns the informer of the resource watched for the PodNetworkKind, and starts it if needed.
func (pnw *podNetworkWatcher) informerFor(podNetworkKindName string, resource schema.GroupVersionResource) (informers.GenericInformer, error) {
	pnw.mu.Lock()
	defer pnw.mu.Unlock()

	if current, exists := pnw.watches[podNetworkKindName]; exists {
		if current.resource == resource {
			return current.informer, nil
		}
		// The resource has changed (e.g. another version is now served).
		close(current.stop)
		delete(pnw.watches, podNetworkKindName)
	}

	informer := metadatainformer.NewFilteredMetadataInformer(
		pnw.metadataClient, resource, metav1.NamespaceAll, 0, cache.Indexers{}, nil,
	)

	if _, err := informer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(interface{}) { pnw.onChange(podNetworkKindName) },
		DeleteFunc: func(interface{}) { pnw.onChange(podNetworkKindName) },
	}); err != nil {
		return nil, fmt.Errorf("failed to add event handler for %s: %w", resource.GroupResource(), err)
	}

	stop := make(chan struct{})
	go informer.Informer().Run(stop)

	pnw.watches[podNetworkKindName] = &podNetworkWatch{resource: resource, informer: informer, stop: stop}

	return informer, nil
}

// Unwatch stops watching the pod network objects of the PodNetworkKind.
func (pnw *podNetworkWatcher) Unwatch(podNetworkKindName string) {
	pnw.mu.Lock()
	defer pnw.mu.Unlock()

	if current, exists := pnw.watches[podNetworkKindName]; exists {
		close(current.stop)
		delete(pnw.watches, podNetworkKindName)
	}
}

// UnwatchAll stops watching all the pod network objects.
func (pnw *podNetworkWatcher) UnwatchAll() {
	pnw.mu.Lock()
	defer pnw.mu.Unlock()

	for podNetworkKindName, current := range pnw.watches {
		close(current.stop)
		delete(pnw.watches, podNetworkKindName)
	}
}
