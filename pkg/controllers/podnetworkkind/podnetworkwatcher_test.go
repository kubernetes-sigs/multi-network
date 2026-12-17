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
	"maps"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	metadatafake "k8s.io/client-go/metadata/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

const watchedPodNetworkKindName = "example-com-mynetwork"

var (
	myNetworksGVR    = schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "mynetworks"}
	otherNetworksGVR = schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "othernetworks"}
)

func myNetworkObj(name string) *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "example.com/v1", Kind: "MyNetwork"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
	}
}

func otherNetworkObj(name string) *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "example.com/v1", Kind: "OtherNetwork"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
	}
}

// assertWatches checks that the resource is watched for the PodNetworkKind and that the previous watches
// are kept: only the watch of the PodNetworkKind is restarted, and only if its resource has changed.
func assertWatches(
	t *testing.T,
	podNetworkWatcher *podNetworkWatcher,
	previousWatches map[string]*podNetworkWatch,
	podNetworkKindName string,
	resource schema.GroupVersionResource,
) {
	t.Helper()
	podNetworkWatcher.mu.Lock()
	defer podNetworkWatcher.mu.Unlock()

	// Check each current watch against the previous ones.
	for name, watch := range podNetworkWatcher.watches {
		previousWatch, existed := previousWatches[name]
		switch {
		// The PodNetworkKind must watch the requested resource.
		case name == podNetworkKindName && watch.resource != resource:
			t.Errorf("%q watches %v, expected %v", name, watch.resource, resource)
		// No watch is added for another PodNetworkKind.
		case !existed && name != podNetworkKindName:
			t.Errorf("unexpected watch of %q", name)
		// A watch whose resource has not changed must be the same instance as before,
		// otherwise it has been stopped and recreated.
		case existed && previousWatch.resource == watch.resource && previousWatch != watch:
			t.Errorf("watch of %q has been restarted", name)
		}
	}

	// No previous watch is removed.
	for name := range previousWatches {
		if _, exists := podNetworkWatcher.watches[name]; !exists {
			t.Errorf("watch of %q has been removed", name)
		}
	}

	// The PodNetworkKind is watched, even if the pod networks could not be synced.
	if _, exists := podNetworkWatcher.watches[podNetworkKindName]; !exists {
		t.Errorf("%q is not watched", podNetworkKindName)
	}
}

// assertPodNetworkLister checks the names of the pod networks listed by the lister,
// a nil lister listing no pod network.
func assertPodNetworkLister(t *testing.T, podNetworkLister cache.GenericLister, expected []string) {
	t.Helper()
	actual := sets.New[string]()
	if podNetworkLister != nil {
		objs, err := podNetworkLister.List(labels.Everything())
		if err != nil {
			t.Fatalf("failed to list pod networks: %v", err)
		}
		for _, obj := range objs {
			actual.Insert(obj.(*metav1.PartialObjectMetadata).Name)
		}
	}
	if diff := cmp.Diff(expected, sets.List(actual), cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("pod networks mismatch (-want +got):\n%s", diff)
	}
}

func TestPodNetworkWatcher_Watch(t *testing.T) {
	// watch watches the resource for the PodNetworkKind before the call of the test.
	watch := func(podNetworkKindName string, resource schema.GroupVersionResource) func(*podNetworkWatcher) {
		return func(podNetworkWatcher *podNetworkWatcher) {
			if _, err := podNetworkWatcher.Watch(t.Context(), podNetworkKindName, resource); err != nil {
				t.Fatalf("failed to watch pod networks: %v", err)
			}
		}
	}

	tests := []struct {
		name                         string
		initialPodNetworkObjects     []runtime.Object
		fakeMetadataClientSetup      func(*metadatafake.FakeMetadataClient)
		customPodNetworkWatcherSetup func(*podNetworkWatcher)
		// podNetworkKindName and resource are the PodNetworkKind and the resource to watch.
		podNetworkKindName string
		resource           schema.GroupVersionResource

		wantErr bool
		// expectedPodNetworks are the names of the pod networks expected to be listed.
		expectedPodNetworks []string
	}{
		{
			name:                     "pod networks are listed",
			initialPodNetworkObjects: []runtime.Object{myNetworkObj("network-a"), myNetworkObj("network-b")},
			podNetworkKindName:       watchedPodNetworkKindName,
			resource:                 myNetworksGVR,
			expectedPodNetworks:      []string{"network-a", "network-b"},
		},
		{
			name:               "no pod network exists",
			podNetworkKindName: watchedPodNetworkKindName,
			resource:           myNetworksGVR,
		},
		{
			name:                     "objects of another resource are not listed",
			initialPodNetworkObjects: []runtime.Object{myNetworkObj("network-a"), otherNetworkObj("other-a")},
			podNetworkKindName:       watchedPodNetworkKindName,
			resource:                 myNetworksGVR,
			expectedPodNetworks:      []string{"network-a"},
		},
		{
			name:                         "watch reused when the same resource is already watched",
			initialPodNetworkObjects:     []runtime.Object{myNetworkObj("network-a")},
			customPodNetworkWatcherSetup: watch(watchedPodNetworkKindName, myNetworksGVR),
			podNetworkKindName:           watchedPodNetworkKindName,
			resource:                     myNetworksGVR,
			expectedPodNetworks:          []string{"network-a"},
		},
		{
			name:                         "watch restarted when another resource is already watched",
			initialPodNetworkObjects:     []runtime.Object{myNetworkObj("network-a"), otherNetworkObj("other-a")},
			customPodNetworkWatcherSetup: watch(watchedPodNetworkKindName, otherNetworksGVR),
			podNetworkKindName:           watchedPodNetworkKindName,
			resource:                     myNetworksGVR,
			expectedPodNetworks:          []string{"network-a"},
		},
		{
			name:                         "watch started when the same resource is watched for another PodNetworkKind",
			initialPodNetworkObjects:     []runtime.Object{myNetworkObj("network-a")},
			customPodNetworkWatcherSetup: watch("other-pnk", myNetworksGVR),
			podNetworkKindName:           watchedPodNetworkKindName,
			resource:                     myNetworksGVR,
			expectedPodNetworks:          []string{"network-a"},
		},
		{
			name:                     "pod networks cannot be synced",
			initialPodNetworkObjects: []runtime.Object{myNetworkObj("network-a")},
			fakeMetadataClientSetup: func(fakeMetadataClient *metadatafake.FakeMetadataClient) {
				fakeMetadataClient.PrependReactor("list", "mynetworks", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, fmt.Errorf("list forbidden")
				})
			},
			podNetworkKindName: watchedPodNetworkKindName,
			resource:           myNetworksGVR,
			wantErr:            true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()

			fakeMetadataClient := newFakeMetadataClient(tt.initialPodNetworkObjects...)
			if tt.fakeMetadataClientSetup != nil {
				tt.fakeMetadataClientSetup(fakeMetadataClient)
			}
			podNetworkWatcher := newPodNetworkWatcher(fakeMetadataClient, func(string) {})
			t.Cleanup(podNetworkWatcher.UnwatchAll)
			if tt.customPodNetworkWatcherSetup != nil {
				tt.customPodNetworkWatcherSetup(podNetworkWatcher)
			}

			previousWatches := maps.Clone(podNetworkWatcher.watches)

			podNetworkLister, err := podNetworkWatcher.Watch(ctx, tt.podNetworkKindName, tt.resource)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Watch() error = %v, wantErr %v", err, tt.wantErr)
			}

			assertWatches(t, podNetworkWatcher, previousWatches, tt.podNetworkKindName, tt.resource)
			assertPodNetworkLister(t, podNetworkLister, tt.expectedPodNetworks)
		})
	}
}

func TestPodNetworkWatcher_OnChange(t *testing.T) {
	// watch watches the resource for the PodNetworkKind.
	watch := func(podNetworkKindName string, resource schema.GroupVersionResource) func(*podNetworkWatcher) {
		return func(podNetworkWatcher *podNetworkWatcher) {
			if _, err := podNetworkWatcher.Watch(t.Context(), podNetworkKindName, resource); err != nil {
				t.Fatalf("failed to watch pod networks: %v", err)
			}
		}
	}

	// stopWatchesWith calls stop and waits for the watches it removed or restarted to be stopped,
	// so that the changes happening afterwards cannot be notified by them.
	stopWatchesWith := func(stop func(*podNetworkWatcher)) func(*podNetworkWatcher) {
		return func(podNetworkWatcher *podNetworkWatcher) {
			previousWatches := maps.Clone(podNetworkWatcher.watches)
			stop(podNetworkWatcher)
			for podNetworkKindName, previousWatch := range previousWatches {
				if podNetworkWatcher.watches[podNetworkKindName] == previousWatch {
					continue
				}
				err := wait.PollUntilContextTimeout(t.Context(), 10*time.Millisecond, 2*time.Second, true, func(context.Context) (bool, error) {
					return previousWatch.informer.Informer().IsStopped(), nil
				})
				if err != nil {
					t.Fatalf("failed to wait for the watch of %q to be stopped: %v", podNetworkKindName, err)
				}
			}
		}
	}

	createMyNetwork := func(tracker k8stesting.ObjectTracker) error {
		return tracker.Create(myNetworksGVR, myNetworkObj("network-a"), "default")
	}
	createOtherNetwork := func(tracker k8stesting.ObjectTracker) error {
		return tracker.Create(otherNetworksGVR, otherNetworkObj("other-a"), "default")
	}
	createMyNetworkAndOtherNetwork := func(tracker k8stesting.ObjectTracker) error {
		return errors.Join(createMyNetwork(tracker), createOtherNetwork(tracker))
	}

	// In each test, mynetworks are watched for "example-com-mynetwork" and othernetworks for "other-pnk".
	tests := []struct {
		name                     string
		initialPodNetworkObjects []runtime.Object
		// customPodNetworkWatcherSetup is called once the resources are watched.
		customPodNetworkWatcherSetup func(*podNetworkWatcher)
		// change is applied once the resources are watched.
		change func(k8stesting.ObjectTracker) error

		// expectedChanges are the names of the PodNetworkKinds expected to be notified,
		// including for the pod networks existing when the resources start to be watched.
		expectedChanges []string
	}{
		{
			name:            "created pod network is notified",
			change:          createMyNetwork,
			expectedChanges: []string{"example-com-mynetwork"},
		},
		{
			name:            "created pod network of another resource is notified to its PodNetworkKind",
			change:          createOtherNetwork,
			expectedChanges: []string{"other-pnk"},
		},
		{
			name:                     "deleted pod network is notified",
			initialPodNetworkObjects: []runtime.Object{myNetworkObj("network-a")},
			change: func(tracker k8stesting.ObjectTracker) error {
				return tracker.Delete(myNetworksGVR, "default", "network-a")
			},
			// The existing pod network is notified, then its deletion.
			expectedChanges: []string{"example-com-mynetwork", "example-com-mynetwork"},
		},
		{
			name:                     "updated pod network is not notified",
			initialPodNetworkObjects: []runtime.Object{myNetworkObj("network-a")},
			change: func(tracker k8stesting.ObjectTracker) error {
				podNetwork := myNetworkObj("network-a")
				podNetwork.Labels = map[string]string{"updated": "true"}
				return tracker.Update(myNetworksGVR, podNetwork, "default")
			},
			// Only the existing pod network is notified.
			expectedChanges: []string{"example-com-mynetwork"},
		},
		{
			name:                         "created pod network is notified to all the PodNetworkKinds watching the resource",
			customPodNetworkWatcherSetup: watch("third-pnk", myNetworksGVR),
			change:                       createMyNetwork,
			expectedChanges:              []string{"example-com-mynetwork", "third-pnk"},
		},
		{
			name: "created pod network is not notified after Unwatch while the others are",
			customPodNetworkWatcherSetup: stopWatchesWith(func(podNetworkWatcher *podNetworkWatcher) {
				podNetworkWatcher.Unwatch("example-com-mynetwork")
			}),
			change:          createMyNetworkAndOtherNetwork,
			expectedChanges: []string{"other-pnk"},
		},
		{
			name:                         "created pod networks are not notified after UnwatchAll",
			customPodNetworkWatcherSetup: stopWatchesWith((*podNetworkWatcher).UnwatchAll),
			change:                       createMyNetworkAndOtherNetwork,
		},
		{
			name:                         "only the pod network of the new resource is notified after the watch is restarted",
			customPodNetworkWatcherSetup: stopWatchesWith(watch("example-com-mynetwork", otherNetworksGVR)),
			change:                       createMyNetworkAndOtherNetwork,
			expectedChanges:              []string{"example-com-mynetwork", "other-pnk"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()

			fakeMetadataClient := newFakeMetadataClient(tt.initialPodNetworkObjects...)
			notifications := make(chan string, 10)
			podNetworkWatcher := newPodNetworkWatcher(fakeMetadataClient, func(name string) { notifications <- name })
			t.Cleanup(podNetworkWatcher.UnwatchAll)

			watch("example-com-mynetwork", myNetworksGVR)(podNetworkWatcher)
			watch("other-pnk", otherNetworksGVR)(podNetworkWatcher)
			if tt.customPodNetworkWatcherSetup != nil {
				tt.customPodNetworkWatcherSetup(podNetworkWatcher)
			}
			if err := tt.change(fakeMetadataClient.Tracker()); err != nil {
				t.Fatalf("failed to apply the change: %v", err)
			}

			// Wait for the expected changes to be notified.
			changes := []string{}
			for len(changes) < len(tt.expectedChanges) && ctx.Err() == nil {
				select {
				case name := <-notifications:
					changes = append(changes, name)
				case <-ctx.Done():
				}
			}
			// No other change is notified afterwards.
			select {
			case name := <-notifications:
				changes = append(changes, name)
			case <-time.After(100 * time.Millisecond):
			}
			sortNames := cmpopts.SortSlices(func(a, b string) bool { return a < b })
			if diff := cmp.Diff(tt.expectedChanges, changes, sortNames, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("changes mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
