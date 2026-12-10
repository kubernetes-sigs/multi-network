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

package e2e

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/multi-network-api/apis/v1alpha1"
	"sigs.k8s.io/multi-network/pkg/controllers/podnetworkkind"
)

var _ = Describe("PodNetworkKind Deletion Protection", func() {
	createPodNetworkKind := func(ctx context.Context, name, group, kind string) {
		_, err := multinetworkClient.PodNetworkKinds().Create(ctx, &v1alpha1.PodNetworkKind{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.PodNetworkKindSpec{
				ImplementationType: metav1.GroupKind{Group: group, Kind: kind},
			},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred(), "failed to create PodNetworkKind")
		DeferCleanup(func(ctx context.Context) {
			// The deletion is rejected until the PodNetworkKind is no longer marked as in use.
			Eventually(func(g Gomega) {
				err := multinetworkClient.PodNetworkKinds().Delete(ctx, name, metav1.DeleteOptions{})
				g.Expect(err == nil || apierrors.IsNotFound(err)).To(BeTrue(), "failed to delete PodNetworkKind (err: %v)", err)
			}).WithContext(ctx).WithTimeout(Timeout).WithPolling(Polling).Should(Succeed())
		})
	}

	// expectImplementationTypeReady waits for the condition reported by the controller,
	// which indicates the PodNetworkKind has been reconciled.
	expectImplementationTypeReady := func(ctx context.Context, name string, status metav1.ConditionStatus, reason string) {
		Eventually(func(g Gomega) {
			pnk, err := multinetworkClient.PodNetworkKinds().Get(ctx, name, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			cond := meta.FindStatusCondition(pnk.Status.Conditions, v1alpha1.PodNetworkKindConditionImplementationTypeReady)
			g.Expect(cond).NotTo(BeNil(), "ImplementationTypeReady condition not found")
			g.Expect(cond.Status).To(Equal(status))
			g.Expect(cond.Reason).To(Equal(reason))
		}).WithContext(ctx).WithTimeout(Timeout).WithPolling(Polling).Should(Succeed())
	}

	expectInUseAnnotation := func(ctx context.Context, name string, expected bool) {
		Eventually(func(g Gomega) {
			pnk, err := multinetworkClient.PodNetworkKinds().Get(ctx, name, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			if expected {
				g.Expect(pnk.Annotations).To(HaveKey(podnetworkkind.PodNetworkKindInUseAnnotation))
			} else {
				g.Expect(pnk.Annotations).NotTo(HaveKey(podnetworkkind.PodNetworkKindInUseAnnotation))
			}
		}).WithContext(ctx).WithTimeout(Timeout).WithPolling(Polling).Should(Succeed())
	}

	deletePodNetworkKind := func(ctx context.Context, name string) {
		err := multinetworkClient.PodNetworkKinds().Delete(ctx, name, metav1.DeleteOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = multinetworkClient.PodNetworkKinds().Get(ctx, name, metav1.GetOptions{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "PodNetworkKind still exists (err: %v)", err)
	}

	It("should allow deletion when no pod network object exists", func(ctx context.Context) {
		group := "deletion.empty.e2e.example.com"
		kind := "EmptyNet"
		plural := "emptynets"
		resourceTypeName := plural + "." + group
		pnkName := "e2e-deletion-no-pod-network"

		By("creating the Resource Type")
		createCRD(ctx, resourceTypeName, group, kind, plural)
		DeferCleanup(func(ctx context.Context) {
			_ = apiextensionsClient.ApiextensionsV1().CustomResourceDefinitions().Delete(ctx, resourceTypeName, metav1.DeleteOptions{})
		})

		By("creating the PodNetworkKind")
		createPodNetworkKind(ctx, pnkName, group, kind)

		By("waiting for the PodNetworkKind to be reconciled")
		expectImplementationTypeReady(ctx, pnkName, metav1.ConditionTrue, v1alpha1.PodNetworkKindReasonCompliant)

		By("verifying the PodNetworkKind is not marked as in use")
		Consistently(func(g Gomega) {
			pnk, err := multinetworkClient.PodNetworkKinds().Get(ctx, pnkName, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(pnk.Annotations).NotTo(HaveKey(podnetworkkind.PodNetworkKindInUseAnnotation))
		}).WithContext(ctx).WithTimeout(5 * time.Second).WithPolling(Polling).Should(Succeed())

		By("deleting the PodNetworkKind")
		deletePodNetworkKind(ctx, pnkName)
	})

	It("should allow deletion when the Resource Type does not exist", func(ctx context.Context) {
		pnkName := "e2e-deletion-no-resource-type"

		By("creating the PodNetworkKind")
		createPodNetworkKind(ctx, pnkName, "deletion.missing.e2e.example.com", "MissingNet")

		By("waiting for the PodNetworkKind to be reconciled")
		expectImplementationTypeReady(ctx, pnkName, metav1.ConditionFalse, v1alpha1.PodNetworkKindReasonResourceTypeNotFound)

		By("verifying the PodNetworkKind is not marked as in use")
		pnk, err := multinetworkClient.PodNetworkKinds().Get(ctx, pnkName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pnk.Annotations).NotTo(HaveKey(podnetworkkind.PodNetworkKindInUseAnnotation))

		By("deleting the PodNetworkKind")
		deletePodNetworkKind(ctx, pnkName)
	})

	It("should reject deletion while a pod network object exists and allow it once all are deleted", func(ctx context.Context) {
		group := "deletion.blocked.e2e.example.com"
		kind := "BlockedNet"
		plural := "blockednets"
		resourceTypeName := plural + "." + group
		pnkName := "e2e-deletion-blocked"
		podNetworkName := "my-network"
		podNetworks := dynamicClient.Resource(schema.GroupVersionResource{Group: group, Version: "v1alpha1", Resource: plural})

		By("creating the Resource Type")
		createCRD(ctx, resourceTypeName, group, kind, plural)
		DeferCleanup(func(ctx context.Context) {
			_ = apiextensionsClient.ApiextensionsV1().CustomResourceDefinitions().Delete(ctx, resourceTypeName, metav1.DeleteOptions{})
		})

		By("creating the PodNetworkKind")
		createPodNetworkKind(ctx, pnkName, group, kind)

		By("waiting for the PodNetworkKind to be reconciled")
		expectImplementationTypeReady(ctx, pnkName, metav1.ConditionTrue, v1alpha1.PodNetworkKindReasonCompliant)

		By("creating a pod network object")
		podNetwork := &unstructured.Unstructured{}
		podNetwork.SetAPIVersion(group + "/v1alpha1")
		podNetwork.SetKind(kind)
		podNetwork.SetName(podNetworkName)
		_, err := podNetworks.Create(ctx, podNetwork, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred(), "failed to create pod network object")
		DeferCleanup(func(ctx context.Context) {
			_ = podNetworks.Delete(ctx, podNetworkName, metav1.DeleteOptions{})
		})

		By("waiting for the PodNetworkKind to be marked as in use")
		expectInUseAnnotation(ctx, pnkName, true)

		By("verifying the deletion of the PodNetworkKind is rejected")
		err = multinetworkClient.PodNetworkKinds().Delete(ctx, pnkName, metav1.DeleteOptions{})
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected the deletion to be forbidden (err: %v)", err)
		pnk, err := multinetworkClient.PodNetworkKinds().Get(ctx, pnkName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pnk.DeletionTimestamp).To(BeNil())

		By("deleting the pod network object")
		err = podNetworks.Delete(ctx, podNetworkName, metav1.DeleteOptions{})
		Expect(err).NotTo(HaveOccurred())

		By("waiting for the PodNetworkKind to no longer be marked as in use")
		expectInUseAnnotation(ctx, pnkName, false)

		By("deleting the PodNetworkKind")
		deletePodNetworkKind(ctx, pnkName)
	})
})
