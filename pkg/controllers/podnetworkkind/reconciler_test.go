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
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	authv1 "k8s.io/api/authorization/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsFake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apiextensionsinformers "k8s.io/apiextensions-apiserver/pkg/client/informers/externalversions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/multi-network-api/apis/v1alpha1"
	podNetworkKindFake "sigs.k8s.io/multi-network-api/pkg/client/clientset/versioned/fake"
	podNetworkKindInformers "sigs.k8s.io/multi-network-api/pkg/client/informers/externalversions"
	"sigs.k8s.io/multi-network/pkg/ruleswatcher"
)

// newFakeMetadataClient returns a fake metadata client serving the provided objects.
func newFakeMetadataClient(objects ...runtime.Object) *metadatafake.FakeMetadataClient {
	scheme := metadatafake.NewTestScheme()
	_ = metav1.AddMetaToScheme(scheme)
	return metadatafake.NewSimpleMetadataClient(scheme, objects...)
}

func newReconciler(
	ctx context.Context,
	t *testing.T,
	initialPodNetworkKindObjects []runtime.Object,
	initialCRDObjects []runtime.Object,
	initialPodNetworkObjects []runtime.Object,
) (*fake.Clientset, *podNetworkKindFake.Clientset, *apiextensionsFake.Clientset, *ruleswatcher.Watcher, *PodNetworkKindReconciler) {
	fakeKubeClient := fake.NewSimpleClientset()
	fakeMultiNetworkClient := podNetworkKindFake.NewSimpleClientset(initialPodNetworkKindObjects...)
	fakeApiExtensionsClient := apiextensionsFake.NewSimpleClientset(initialCRDObjects...)

	networkKindInformerFactory := podNetworkKindInformers.NewSharedInformerFactory(fakeMultiNetworkClient, 0)
	apiextensionsInformerFactory := apiextensionsinformers.NewSharedInformerFactory(fakeApiExtensionsClient, 0)

	ruleWatcher := ruleswatcher.New(fakeKubeClient)

	crdIndexer := apiextensionsInformerFactory.Apiextensions().V1().CustomResourceDefinitions().Informer().GetIndexer()
	pnkIndexer := networkKindInformerFactory.Multinetwork().V1alpha1().PodNetworkKinds().Informer().GetIndexer()

	if err := AddCustomResourceDefinitionIndexers(crdIndexer); err != nil {
		t.Fatal("failed to add CRD indexers:", err)
	}
	if err := AddPodNetworkKindIndexers(pnkIndexer); err != nil {
		t.Fatal("failed to add PodNetworkKind indexers:", err)
	}

	podNetworkWatcher := newPodNetworkWatcher(newFakeMetadataClient(initialPodNetworkObjects...), func(string) {})
	t.Cleanup(podNetworkWatcher.UnwatchAll)

	reconciler := NewPodNetworkKindReconciler(
		crdIndexer,
		pnkIndexer,
		networkKindInformerFactory.Multinetwork().V1alpha1().PodNetworkKinds().Lister(),
		fakeMultiNetworkClient.MultinetworkV1alpha1().PodNetworkKinds(),
		ruleWatcher,
		fakeKubeClient,
		podNetworkWatcher,
	)

	networkKindInformerFactory.Start(ctx.Done())
	apiextensionsInformerFactory.Start(ctx.Done())
	networkKindInformerFactory.WaitForCacheSync(ctx.Done())
	apiextensionsInformerFactory.WaitForCacheSync(ctx.Done())

	return fakeKubeClient, fakeMultiNetworkClient, fakeApiExtensionsClient, ruleWatcher, reconciler
}

// assertWatchedResources checks the resources watched by the podNetworkWatcher, by PodNetworkKind name.
func assertWatchedResources(t *testing.T, podNetworkWatcher *podNetworkWatcher, expected map[string]schema.GroupVersionResource) {
	t.Helper()
	podNetworkWatcher.mu.Lock()
	defer podNetworkWatcher.mu.Unlock()
	actual := map[string]schema.GroupVersionResource{}
	for podNetworkKindName, watch := range podNetworkWatcher.watches {
		actual[podNetworkKindName] = watch.resource
	}
	if diff := cmp.Diff(expected, actual, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("watches mismatch (-want +got):\n%s", diff)
	}
}

func TestPodNetworkKindReconciler_Reconcile(t *testing.T) {
	podNetworkKindObj := func() *v1alpha1.PodNetworkKind {
		return &v1alpha1.PodNetworkKind{
			ObjectMeta: metav1.ObjectMeta{Name: "example-com-mynetwork"},
			Spec: v1alpha1.PodNetworkKindSpec{
				ImplementationType: metav1.GroupKind{Group: "example.com", Kind: "MyNetwork"},
			},
		}
	}

	inUsePodNetworkKindObj := func() *v1alpha1.PodNetworkKind {
		nk := podNetworkKindObj()
		nk.Annotations = map[string]string{PodNetworkKindInUseAnnotation: "true"}
		return nk
	}

	compliantCondition := func() []metav1.Condition {
		return []metav1.Condition{{
			Type:   v1alpha1.PodNetworkKindConditionImplementationTypeReady,
			Status: metav1.ConditionTrue,
			Reason: v1alpha1.PodNetworkKindReasonCompliant,
		}}
	}

	resourceTypeNotFoundCondition := func() []metav1.Condition {
		return []metav1.Condition{{
			Type:    v1alpha1.PodNetworkKindConditionImplementationTypeReady,
			Status:  metav1.ConditionFalse,
			Reason:  v1alpha1.PodNetworkKindReasonResourceTypeNotFound,
			Message: "Resource Type not found",
		}}
	}

	readyCRD := func() *apiextensionsv1.CustomResourceDefinition {
		return &apiextensionsv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "mynetworks.example.com"},
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{
				Group: "example.com",
				Names: apiextensionsv1.CustomResourceDefinitionNames{
					Kind:       "MyNetwork",
					Plural:     "mynetworks",
					Categories: v1alpha1.Categories,
				},
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
					{Name: "v1", Served: true, Storage: true},
				},
			},
			Status: apiextensionsv1.CustomResourceDefinitionStatus{
				Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{
					{Type: apiextensionsv1.Established, Status: apiextensionsv1.ConditionTrue},
					{Type: apiextensionsv1.NamesAccepted, Status: apiextensionsv1.ConditionTrue},
				},
			},
		}
	}

	allowRules := func(fakeKubeClient *fake.Clientset) {
		fakeKubeClient.PrependReactor("create", "selfsubjectrulesreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, &authv1.SelfSubjectRulesReview{
				Status: authv1.SubjectRulesReviewStatus{
					ResourceRules: []authv1.ResourceRule{
						{
							Verbs:     []string{"list", "watch"},
							APIGroups: []string{"example.com"},
							Resources: []string{"mynetworks"},
						},
					},
				},
			}, nil
		})
	}

	myNetworksResource := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "mynetworks"}
	podsResource := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}

	podNetworkObj := func() *metav1.PartialObjectMetadata {
		return &metav1.PartialObjectMetadata{
			TypeMeta:   metav1.TypeMeta{APIVersion: "example.com/v1", Kind: "MyNetwork"},
			ObjectMeta: metav1.ObjectMeta{Name: "my-network", Namespace: "default"},
		}
	}

	// watch watches the resource for the PodNetworkKind before the reconciliation.
	watch := func(podNetworkKindName string, resource schema.GroupVersionResource) func(*podNetworkWatcher) {
		return func(podNetworkWatcher *podNetworkWatcher) {
			if _, err := podNetworkWatcher.Watch(t.Context(), podNetworkKindName, resource); err != nil {
				t.Fatalf("failed to watch pod networks: %v", err)
			}
		}
	}

	tests := []struct {
		name                         string
		initialPodNetworkKindObjects []runtime.Object
		initialCRDObjects            []runtime.Object
		initialPodNetworkObjects     []runtime.Object
		fakeKubeClientSetup          func(*fake.Clientset)
		fakeMultiNetworkClientSetup  func(*podNetworkKindFake.Clientset)
		customReconcilerSetup        func(*PodNetworkKindReconciler)
		customPodNetworkWatcherSetup func(*podNetworkWatcher)
		podNetworkKindName           string

		wantErr                bool
		expectedPodNetworkKind *v1alpha1.PodNetworkKind
		// expectedWatches are the resources expected to be watched after the reconciliation, by PodNetworkKind name.
		expectedWatches map[string]schema.GroupVersionResource
	}{
		{
			name:               "PodNetworkKind not found is no longer watched",
			podNetworkKindName: "example-com-mynetwork",
			customPodNetworkWatcherSetup: func(podNetworkWatcher *podNetworkWatcher) {
				watch("example-com-mynetwork", myNetworksResource)(podNetworkWatcher)
				watch("other-pnk", myNetworksResource)(podNetworkWatcher)
			},
			// The other PodNetworkKinds are still watched.
			expectedWatches: map[string]schema.GroupVersionResource{"other-pnk": myNetworksResource},
		},
		{
			name: "native resource type found and compliant",
			initialPodNetworkKindObjects: []runtime.Object{
				&v1alpha1.PodNetworkKind{
					ObjectMeta: metav1.ObjectMeta{Name: "native-net"},
					Spec: v1alpha1.PodNetworkKindSpec{
						ImplementationType: metav1.GroupKind{Group: "", Kind: "Pod"},
					},
				},
			},
			fakeKubeClientSetup: func(fakeKubeClient *fake.Clientset) {
				fakeKubeClient.Resources = []*metav1.APIResourceList{
					// Resources of other groups are skipped.
					{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{{Name: "pods", Kind: "Pod"}}},
					{
						GroupVersion: "v1",
						APIResources: []metav1.APIResource{
							// Subresources are skipped.
							{Name: "pods/status", Kind: "Pod"},
							{Name: "pods", Kind: "Pod"},
						},
					},
				}
				fakeKubeClient.PrependReactor("create", "selfsubjectrulesreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
					return true, &authv1.SelfSubjectRulesReview{
						Status: authv1.SubjectRulesReviewStatus{
							ResourceRules: []authv1.ResourceRule{
								{
									Verbs:     []string{"list", "watch"},
									APIGroups: []string{""},
									Resources: []string{"pods"},
								},
							},
						},
					}, nil
				})
			},
			podNetworkKindName: "native-net",
			expectedWatches:    map[string]schema.GroupVersionResource{"native-net": podsResource},
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := &v1alpha1.PodNetworkKind{
					ObjectMeta: metav1.ObjectMeta{Name: "native-net"},
					Spec: v1alpha1.PodNetworkKindSpec{
						ImplementationType: metav1.GroupKind{Group: "", Kind: "Pod"},
					},
				}
				nk.Status.Conditions = []metav1.Condition{{
					Type:    v1alpha1.PodNetworkKindConditionImplementationTypeReady,
					Status:  metav1.ConditionTrue,
					Reason:  v1alpha1.PodNetworkKindReasonCompliant,
					Message: "",
				}}
				return nk
			}(),
		},
		{
			name:                         "missing RBAC",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			initialCRDObjects:            []runtime.Object{readyCRD()},
			podNetworkKindName:           "example-com-mynetwork",
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Status.Conditions = []metav1.Condition{{
					Type:    v1alpha1.PodNetworkKindConditionImplementationTypeReady,
					Status:  metav1.ConditionFalse,
					Reason:  v1alpha1.PodNetworkKindReasonMissingRBAC,
					Message: "Insufficient permissions to access the Resources",
				}}
				return nk
			}(),
		},
		{
			name:                         "missing RBAC when only the list permission is granted",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			initialCRDObjects:            []runtime.Object{readyCRD()},
			fakeKubeClientSetup: func(fakeKubeClient *fake.Clientset) {
				fakeKubeClient.PrependReactor("create", "selfsubjectrulesreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
					return true, &authv1.SelfSubjectRulesReview{
						Status: authv1.SubjectRulesReviewStatus{
							ResourceRules: []authv1.ResourceRule{
								{
									Verbs:     []string{"list"},
									APIGroups: []string{"example.com"},
									Resources: []string{"mynetworks"},
								},
							},
						},
					}, nil
				})
			},
			podNetworkKindName: "example-com-mynetwork",
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Status.Conditions = []metav1.Condition{{
					Type:    v1alpha1.PodNetworkKindConditionImplementationTypeReady,
					Status:  metav1.ConditionFalse,
					Reason:  v1alpha1.PodNetworkKindReasonMissingRBAC,
					Message: "Insufficient permissions to access the Resources",
				}}
				return nk
			}(),
		},
		{
			name:                         "missing RBAC on a watched and in-use PodNetworkKind",
			initialPodNetworkKindObjects: []runtime.Object{inUsePodNetworkKindObj()},
			initialCRDObjects:            []runtime.Object{readyCRD()},
			initialPodNetworkObjects:     []runtime.Object{podNetworkObj()},
			// The annotation and the watch are removed even if pod networks exist.
			customPodNetworkWatcherSetup: watch("example-com-mynetwork", myNetworksResource),
			podNetworkKindName:           "example-com-mynetwork",
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Status.Conditions = []metav1.Condition{{
					Type:    v1alpha1.PodNetworkKindConditionImplementationTypeReady,
					Status:  metav1.ConditionFalse,
					Reason:  v1alpha1.PodNetworkKindReasonMissingRBAC,
					Message: "Insufficient permissions to access the Resources",
				}}
				return nk
			}(),
		},
		{
			name:                         "compliant",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			initialCRDObjects:            []runtime.Object{readyCRD()},
			fakeKubeClientSetup:          allowRules,
			podNetworkKindName:           "example-com-mynetwork",
			expectedWatches:              map[string]schema.GroupVersionResource{"example-com-mynetwork": myNetworksResource},
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Status.Conditions = []metav1.Condition{{
					Type:    v1alpha1.PodNetworkKindConditionImplementationTypeReady,
					Status:  metav1.ConditionTrue,
					Reason:  v1alpha1.PodNetworkKindReasonCompliant,
					Message: "",
				}}
				return nk
			}(),
		},
		{
			name:                         "first served version of the resource type is watched",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			initialCRDObjects: []runtime.Object{func() *apiextensionsv1.CustomResourceDefinition {
				crd := readyCRD()
				crd.Spec.Versions = []apiextensionsv1.CustomResourceDefinitionVersion{
					{Name: "v1alpha1", Served: false},
					{Name: "v1", Served: true, Storage: true},
					{Name: "v2", Served: true},
				}
				return crd
			}()},
			fakeKubeClientSetup: allowRules,
			podNetworkKindName:  "example-com-mynetwork",
			expectedWatches:     map[string]schema.GroupVersionResource{"example-com-mynetwork": myNetworksResource},
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Status.Conditions = compliantCondition()
				return nk
			}(),
		},
		{
			name: "Resource Type not found becomes compliant",
			initialPodNetworkKindObjects: []runtime.Object{func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Status.Conditions = resourceTypeNotFoundCondition()
				return nk
			}()},
			initialCRDObjects:   []runtime.Object{readyCRD()},
			fakeKubeClientSetup: allowRules,
			podNetworkKindName:  "example-com-mynetwork",
			expectedWatches:     map[string]schema.GroupVersionResource{"example-com-mynetwork": myNetworksResource},
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Status.Conditions = compliantCondition()
				return nk
			}(),
		},
		{
			name: "type conflict on newer PodNetworkKind",
			initialPodNetworkKindObjects: []runtime.Object{
				func() *v1alpha1.PodNetworkKind {
					nk := podNetworkKindObj()
					nk.Name = "older-pnk"
					nk.CreationTimestamp = metav1.Time{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
					return nk
				}(),
				func() *v1alpha1.PodNetworkKind {
					nk := inUsePodNetworkKindObj()
					nk.Name = "newer-pnk"
					nk.CreationTimestamp = metav1.Time{Time: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}
					return nk
				}(),
			},
			initialCRDObjects:        []runtime.Object{readyCRD()},
			initialPodNetworkObjects: []runtime.Object{podNetworkObj()},
			// The annotation and the watch are removed even if pod networks exist.
			customPodNetworkWatcherSetup: watch("newer-pnk", myNetworksResource),
			fakeKubeClientSetup:          allowRules,
			podNetworkKindName:           "newer-pnk",
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Name = "newer-pnk"
				nk.CreationTimestamp = metav1.Time{Time: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}
				nk.Status.Conditions = []metav1.Condition{{
					Type:    v1alpha1.PodNetworkKindConditionImplementationTypeReady,
					Status:  metav1.ConditionFalse,
					Reason:  v1alpha1.PodNetworkKindReasonTypeConflict,
					Message: "Another PodNetworkKind already references the same ImplementationType",
				}}
				return nk
			}(),
		},
		{
			name: "strictly older PodNetworkKind remains compliant when newer conflict exists",
			initialPodNetworkKindObjects: []runtime.Object{
				func() *v1alpha1.PodNetworkKind {
					nk := podNetworkKindObj()
					nk.Name = "older-pnk"
					nk.CreationTimestamp = metav1.Time{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
					return nk
				}(),
				func() *v1alpha1.PodNetworkKind {
					nk := podNetworkKindObj()
					nk.Name = "newer-pnk"
					nk.CreationTimestamp = metav1.Time{Time: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}
					return nk
				}(),
			},
			initialCRDObjects:   []runtime.Object{readyCRD()},
			fakeKubeClientSetup: allowRules,
			podNetworkKindName:  "older-pnk",
			expectedWatches:     map[string]schema.GroupVersionResource{"older-pnk": myNetworksResource},
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Name = "older-pnk"
				nk.CreationTimestamp = metav1.Time{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
				nk.Status.Conditions = []metav1.Condition{{
					Type:    v1alpha1.PodNetworkKindConditionImplementationTypeReady,
					Status:  metav1.ConditionTrue,
					Reason:  v1alpha1.PodNetworkKindReasonCompliant,
					Message: "",
				}}
				return nk
			}(),
		},
		{
			name: "type conflict on both PodNetworkKinds with identical creationTimestamp",
			initialPodNetworkKindObjects: []runtime.Object{
				func() *v1alpha1.PodNetworkKind {
					nk := podNetworkKindObj()
					nk.Name = "pnk-a"
					nk.CreationTimestamp = metav1.Time{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
					return nk
				}(),
				func() *v1alpha1.PodNetworkKind {
					nk := podNetworkKindObj()
					nk.Name = "pnk-b"
					nk.CreationTimestamp = metav1.Time{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
					return nk
				}(),
			},
			initialCRDObjects:   []runtime.Object{readyCRD()},
			fakeKubeClientSetup: allowRules,
			podNetworkKindName:  "pnk-a",
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Name = "pnk-a"
				nk.CreationTimestamp = metav1.Time{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
				nk.Status.Conditions = []metav1.Condition{{
					Type:    v1alpha1.PodNetworkKindConditionImplementationTypeReady,
					Status:  metav1.ConditionFalse,
					Reason:  v1alpha1.PodNetworkKindReasonTypeConflict,
					Message: "Another PodNetworkKind already references the same ImplementationType",
				}}
				return nk
			}(),
		},
		{
			name: "status has not changed",
			initialPodNetworkKindObjects: []runtime.Object{func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Status.Conditions = []metav1.Condition{{
					Type:               v1alpha1.PodNetworkKindConditionImplementationTypeReady,
					Status:             metav1.ConditionTrue,
					Reason:             v1alpha1.PodNetworkKindReasonCompliant,
					Message:            "",
					ObservedGeneration: nk.Generation,
				}}
				return nk
			}()},
			initialCRDObjects:   []runtime.Object{readyCRD()},
			fakeKubeClientSetup: allowRules,
			fakeMultiNetworkClientSetup: func(fakeMultiNetworkClient *podNetworkKindFake.Clientset) {
				fakeMultiNetworkClient.PrependReactor("update", "podnetworkkinds", func(action k8stesting.Action) (bool, runtime.Object, error) {
					t.Errorf("UpdateStatus should not have been called when status did not change")
					return true, nil, nil
				})
			},
			podNetworkKindName: "example-com-mynetwork",
			expectedWatches:    map[string]schema.GroupVersionResource{"example-com-mynetwork": myNetworksResource},
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Status.Conditions = []metav1.Condition{{
					Type:               v1alpha1.PodNetworkKindConditionImplementationTypeReady,
					Status:             metav1.ConditionTrue,
					Reason:             v1alpha1.PodNetworkKindReasonCompliant,
					Message:            "",
					ObservedGeneration: nk.Generation,
				}}
				return nk
			}(),
		},
		{
			name:                         "failed status update",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			initialCRDObjects:            []runtime.Object{readyCRD()},
			fakeKubeClientSetup:          allowRules,
			fakeMultiNetworkClientSetup: func(fakeMultiNetworkClient *podNetworkKindFake.Clientset) {
				fakeMultiNetworkClient.PrependReactor("update", "podnetworkkinds", func(action k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, fmt.Errorf("update failed")
				})
			},
			podNetworkKindName: "example-com-mynetwork",
			wantErr:            true,
		},
		{
			name:                         "unexpected object type in CRD indexer",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			customReconcilerSetup: func(nkr *PodNetworkKindReconciler) {
				nkr.customResourceDefinitionIndexer = cache.NewIndexer(
					func(obj interface{}) (string, error) { return "test-key", nil },
					cache.Indexers{
						groupKindCustomResourceDefinitionIndex: func(obj interface{}) ([]string, error) {
							return []string{(&metav1.GroupKind{Group: "example.com", Kind: "MyNetwork"}).String()}, nil
						},
					},
				)
				_ = nkr.customResourceDefinitionIndexer.Add(&v1alpha1.PodNetworkKind{
					ObjectMeta: metav1.ObjectMeta{Name: "unexpected-object"},
				})
			},
			podNetworkKindName: "example-com-mynetwork",
			wantErr:            true,
		},
		{
			name:                         "multiple CRDs for the same GroupKind",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			customReconcilerSetup: func(nkr *PodNetworkKindReconciler) {
				for _, name := range []string{"mynetworks.example.com", "othernetworks.example.com"} {
					crd := readyCRD()
					crd.Name = name
					_ = nkr.customResourceDefinitionIndexer.Add(crd)
				}
			},
			podNetworkKindName: "example-com-mynetwork",
			wantErr:            true,
		},
		{
			name:                         "missing CRD index",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			customReconcilerSetup: func(nkr *PodNetworkKindReconciler) {
				nkr.customResourceDefinitionIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			},
			podNetworkKindName: "example-com-mynetwork",
			wantErr:            true,
		},
		{
			name:                         "missing PodNetworkKind index",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			customReconcilerSetup: func(nkr *PodNetworkKindReconciler) {
				nkr.podNetworkKindIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			},
			podNetworkKindName: "example-com-mynetwork",
			wantErr:            true,
		},
		{
			name:                         "Resource Type not found without clientset",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			customReconcilerSetup: func(nkr *PodNetworkKindReconciler) {
				nkr.clientset = nil
			},
			podNetworkKindName: "example-com-mynetwork",
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Status.Conditions = resourceTypeNotFoundCondition()
				return nk
			}(),
		},
		{
			name:                         "discovery error of the implementation type group returns error",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			fakeKubeClientSetup: func(fakeKubeClient *fake.Clientset) {
				fakeKubeClient.PrependReactor("get", "resource", func(action k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{
						{Group: "example.com", Version: "v1"}: fmt.Errorf("group unavailable"),
					}}
				})
			},
			podNetworkKindName: "example-com-mynetwork",
			wantErr:            true,
		},
		{
			name:                         "discovery error of another group is ignored",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			fakeKubeClientSetup: func(fakeKubeClient *fake.Clientset) {
				fakeKubeClient.PrependReactor("get", "resource", func(action k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{
						{Group: "other.example.com", Version: "v1"}: fmt.Errorf("group unavailable"),
					}}
				})
			},
			podNetworkKindName: "example-com-mynetwork",
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Status.Conditions = resourceTypeNotFoundCondition()
				return nk
			}(),
		},
		{
			name:                         "discovery error of another group is ignored when the resource type is found",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			fakeKubeClientSetup: func(fakeKubeClient *fake.Clientset) {
				allowRules(fakeKubeClient)
				fakeKubeClient.Resources = []*metav1.APIResourceList{
					{GroupVersion: "example.com/v1", APIResources: []metav1.APIResource{{Name: "mynetworks", Kind: "MyNetwork"}}},
				}
				fakeKubeClient.PrependReactor("get", "resource", func(action k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{
						{Group: "other.example.com", Version: "v1"}: fmt.Errorf("group unavailable"),
					}}
				})
			},
			podNetworkKindName: "example-com-mynetwork",
			expectedWatches:    map[string]schema.GroupVersionResource{"example-com-mynetwork": myNetworksResource},
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Status.Conditions = compliantCondition()
				return nk
			}(),
		},
		{
			name:                         "discovery error returns error",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			fakeKubeClientSetup: func(fakeKubeClient *fake.Clientset) {
				fakeKubeClient.PrependReactor("get", "resource", func(action k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, fmt.Errorf("discovery connection refused")
				})
			},
			podNetworkKindName: "example-com-mynetwork",
			wantErr:            true,
		},
		{
			name: "annotation set when a pod network exists while preserving existing annotations",
			initialPodNetworkKindObjects: []runtime.Object{func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Annotations = map[string]string{"example.com/other": "value"}
				return nk
			}()},
			initialCRDObjects:        []runtime.Object{readyCRD()},
			initialPodNetworkObjects: []runtime.Object{podNetworkObj()},
			fakeKubeClientSetup:      allowRules,
			podNetworkKindName:       "example-com-mynetwork",
			expectedWatches:          map[string]schema.GroupVersionResource{"example-com-mynetwork": myNetworksResource},
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := inUsePodNetworkKindObj()
				nk.Annotations["example.com/other"] = "value"
				nk.Status.Conditions = compliantCondition()
				return nk
			}(),
		},
		{
			name:                         "watch restarted when another resource was watched",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			initialCRDObjects:            []runtime.Object{readyCRD()},
			initialPodNetworkObjects:     []runtime.Object{podNetworkObj()},
			customPodNetworkWatcherSetup: watch("example-com-mynetwork", podsResource),
			fakeKubeClientSetup:          allowRules,
			podNetworkKindName:           "example-com-mynetwork",
			expectedWatches:              map[string]schema.GroupVersionResource{"example-com-mynetwork": myNetworksResource},
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := inUsePodNetworkKindObj()
				nk.Status.Conditions = compliantCondition()
				return nk
			}(),
		},
		{
			name:                         "annotation kept while a pod network exists",
			initialPodNetworkKindObjects: []runtime.Object{inUsePodNetworkKindObj()},
			initialCRDObjects:            []runtime.Object{readyCRD()},
			initialPodNetworkObjects:     []runtime.Object{podNetworkObj()},
			fakeMultiNetworkClientSetup: func(fakeMultiNetworkClient *podNetworkKindFake.Clientset) {
				fakeMultiNetworkClient.PrependReactor("patch", "podnetworkkinds", func(action k8stesting.Action) (bool, runtime.Object, error) {
					t.Errorf("Patch should not have been called when the annotation did not change")
					return true, nil, nil
				})
			},
			// The watch is reused as the same resource is already watched.
			customPodNetworkWatcherSetup: watch("example-com-mynetwork", myNetworksResource),
			fakeKubeClientSetup:          allowRules,
			podNetworkKindName:           "example-com-mynetwork",
			expectedWatches:              map[string]schema.GroupVersionResource{"example-com-mynetwork": myNetworksResource},
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := inUsePodNetworkKindObj()
				nk.Status.Conditions = compliantCondition()
				return nk
			}(),
		},
		{
			name: "annotation removed when no pod network exists while preserving existing annotations",
			initialPodNetworkKindObjects: []runtime.Object{func() *v1alpha1.PodNetworkKind {
				nk := inUsePodNetworkKindObj()
				nk.Annotations["example.com/other"] = "value"
				return nk
			}()},
			initialCRDObjects:   []runtime.Object{readyCRD()},
			fakeKubeClientSetup: allowRules,
			podNetworkKindName:  "example-com-mynetwork",
			expectedWatches:     map[string]schema.GroupVersionResource{"example-com-mynetwork": myNetworksResource},
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Annotations = map[string]string{"example.com/other": "value"}
				nk.Status.Conditions = compliantCondition()
				return nk
			}(),
		},
		{
			name: "annotation removed when resource type does not exist anymore",
			initialPodNetworkKindObjects: []runtime.Object{func() *v1alpha1.PodNetworkKind {
				nk := inUsePodNetworkKindObj()
				nk.Status.Conditions = compliantCondition()
				return nk
			}()},
			podNetworkKindName:           "example-com-mynetwork",
			customPodNetworkWatcherSetup: watch("example-com-mynetwork", myNetworksResource),
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Status.Conditions = resourceTypeNotFoundCondition()
				return nk
			}(),
		},
		{
			name:                         "annotation kept when pod networks cannot be synced",
			initialPodNetworkKindObjects: []runtime.Object{inUsePodNetworkKindObj()},
			initialCRDObjects:            []runtime.Object{readyCRD()},
			customReconcilerSetup: func(nkr *PodNetworkKindReconciler) {
				nkr.podNetworkSyncTimeout = 50 * time.Millisecond
			},
			customPodNetworkWatcherSetup: func(podNetworkWatcher *podNetworkWatcher) {
				// The pod networks are never synced as they cannot be listed.
				fakeMetadataClient := podNetworkWatcher.metadataClient.(*metadatafake.FakeMetadataClient)
				fakeMetadataClient.PrependReactor("list", "mynetworks", func(action k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, fmt.Errorf("list forbidden")
				})
			},
			fakeKubeClientSetup: allowRules,
			podNetworkKindName:  "example-com-mynetwork",
			expectedWatches:     map[string]schema.GroupVersionResource{"example-com-mynetwork": myNetworksResource},
			wantErr:             true,
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := inUsePodNetworkKindObj()
				nk.Status.Conditions = compliantCondition()
				return nk
			}(),
		},
		{
			name:                         "annotation removed when resource type has no served version",
			initialPodNetworkKindObjects: []runtime.Object{inUsePodNetworkKindObj()},
			initialCRDObjects: []runtime.Object{func() *apiextensionsv1.CustomResourceDefinition {
				crd := readyCRD()
				crd.Spec.Versions[0].Served = false
				return crd
			}()},
			customPodNetworkWatcherSetup: watch("example-com-mynetwork", myNetworksResource),
			podNetworkKindName:           "example-com-mynetwork",
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Status.Conditions = resourceTypeNotFoundCondition()
				return nk
			}(),
		},
		{
			name:                         "failed to set annotation",
			initialPodNetworkKindObjects: []runtime.Object{podNetworkKindObj()},
			initialCRDObjects:            []runtime.Object{readyCRD()},
			fakeMultiNetworkClientSetup: func(fakeMultiNetworkClient *podNetworkKindFake.Clientset) {
				fakeMultiNetworkClient.PrependReactor("patch", "podnetworkkinds", func(action k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, fmt.Errorf("patch failed")
				})
			},
			initialPodNetworkObjects: []runtime.Object{podNetworkObj()},
			fakeKubeClientSetup:      allowRules,
			podNetworkKindName:       "example-com-mynetwork",
			expectedWatches:          map[string]schema.GroupVersionResource{"example-com-mynetwork": myNetworksResource},
			wantErr:                  true,
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := podNetworkKindObj()
				nk.Status.Conditions = compliantCondition()
				return nk
			}(),
		},
		{
			name:                         "failed to remove annotation",
			initialPodNetworkKindObjects: []runtime.Object{inUsePodNetworkKindObj()},
			initialCRDObjects:            []runtime.Object{readyCRD()},
			fakeMultiNetworkClientSetup: func(fakeMultiNetworkClient *podNetworkKindFake.Clientset) {
				fakeMultiNetworkClient.PrependReactor("patch", "podnetworkkinds", func(action k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, fmt.Errorf("patch failed")
				})
			},
			fakeKubeClientSetup: allowRules,
			podNetworkKindName:  "example-com-mynetwork",
			expectedWatches:     map[string]schema.GroupVersionResource{"example-com-mynetwork": myNetworksResource},
			wantErr:             true,
			expectedPodNetworkKind: func() *v1alpha1.PodNetworkKind {
				nk := inUsePodNetworkKindObj()
				nk.Status.Conditions = compliantCondition()
				return nk
			}(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fakeKubeClient, fakeMultiNetworkClient, _, ruleWatcher, nkr := newReconciler(ctx, t, tt.initialPodNetworkKindObjects, tt.initialCRDObjects, tt.initialPodNetworkObjects)

			if tt.fakeKubeClientSetup != nil {
				tt.fakeKubeClientSetup(fakeKubeClient)
			}
			if tt.fakeMultiNetworkClientSetup != nil {
				tt.fakeMultiNetworkClientSetup(fakeMultiNetworkClient)
			}
			if tt.customReconcilerSetup != nil {
				tt.customReconcilerSetup(nkr)
			}
			if tt.customPodNetworkWatcherSetup != nil {
				tt.customPodNetworkWatcherSetup(nkr.podNetworkWatcher)
			}

			_ = ruleWatcher.Sync(ctx)

			err := nkr.Reconcile(ctx, tt.podNetworkKindName)
			if (err != nil) != tt.wantErr {
				t.Errorf("Reconcile() error = %v, wantErr %v", err, tt.wantErr)
			}

			assertWatchedResources(t, nkr.podNetworkWatcher, tt.expectedWatches)

			if tt.expectedPodNetworkKind != nil {
				nk, getErr := fakeMultiNetworkClient.MultinetworkV1alpha1().PodNetworkKinds().Get(ctx, tt.podNetworkKindName, metav1.GetOptions{})
				if getErr != nil {
					t.Fatalf("failed to get PodNetworkKind: %v", getErr)
				}
				if diff := cmp.Diff(tt.expectedPodNetworkKind, nk,
					cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
					cmpopts.EquateEmpty(),
				); diff != "" {
					t.Errorf("PodNetworkKind mismatch (-want +got):\n%s", diff)
				}
			}
		})
	}
}

func TestNewPodNetworkKindReconciler(t *testing.T) {
	t.Run("successful creation", func(t *testing.T) {
		fakeKubeClient := fake.NewSimpleClientset()
		fakeMultiNetworkClient := podNetworkKindFake.NewSimpleClientset()
		fakeApiExtensionsClient := apiextensionsFake.NewSimpleClientset()

		podNetworkKindInformerFactory := podNetworkKindInformers.NewSharedInformerFactory(fakeMultiNetworkClient, 0)
		apiextensionsInformerFactory := apiextensionsinformers.NewSharedInformerFactory(fakeApiExtensionsClient, 0)

		ruleWatcher := ruleswatcher.New(fakeKubeClient)
		reconciler := NewPodNetworkKindReconciler(
			apiextensionsInformerFactory.Apiextensions().V1().CustomResourceDefinitions().Informer().GetIndexer(),
			podNetworkKindInformerFactory.Multinetwork().V1alpha1().PodNetworkKinds().Informer().GetIndexer(),
			podNetworkKindInformerFactory.Multinetwork().V1alpha1().PodNetworkKinds().Lister(),
			fakeMultiNetworkClient.MultinetworkV1alpha1().PodNetworkKinds(),
			ruleWatcher,
			fakeKubeClient,
			newPodNetworkWatcher(newFakeMetadataClient(), func(string) {}),
		)
		if reconciler == nil {
			t.Fatal("expected reconciler to be non-nil")
		}
	})

	t.Run("indexer function handles CRD and non-CRD objects", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		_, _, _, _, reconciler := newReconciler(ctx, t, nil, nil, nil)
		indexFunc := reconciler.customResourceDefinitionIndexer.GetIndexers()[groupKindCustomResourceDefinitionIndex]
		if indexFunc == nil {
			t.Fatal("expected groupKind index function to be registered")
		}

		// Non-CRD object
		keys, err := indexFunc(&v1alpha1.PodNetworkKind{})
		if err != nil {
			t.Errorf("unexpected error for non-CRD: %v", err)
		}
		if keys != nil {
			t.Errorf("expected nil keys for non-CRD, got %v", keys)
		}

		// Valid CRD
		crd := &apiextensionsv1.CustomResourceDefinition{
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{
				Group: "example.com",
				Names: apiextensionsv1.CustomResourceDefinitionNames{
					Kind: "MyNetwork",
				},
			},
		}
		keys, err = indexFunc(crd)
		if err != nil {
			t.Errorf("unexpected error for CRD: %v", err)
		}
		expectedKey := (&metav1.GroupKind{Group: "example.com", Kind: "MyNetwork"}).String()
		if len(keys) != 1 || keys[0] != expectedKey {
			t.Errorf("expected keys [%q], got %v", expectedKey, keys)
		}
	})
}
