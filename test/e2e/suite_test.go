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
	"flag"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apiextensionsclientset "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	multinetworkclient "sigs.k8s.io/multi-network-api/pkg/client/clientset/versioned/typed/apis/v1alpha1"
)

const (
	Timeout = 60 * time.Second
	Polling = 1 * time.Second
)

var (
	kubeClient          kubernetes.Interface
	dynamicClient       dynamic.Interface
	apiextensionsClient apiextensionsclientset.Interface
	multinetworkClient  *multinetworkclient.MultinetworkV1alpha1Client

	// Service account of the multi-network controller, granted access to the test resource types.
	controllerServiceAccountName      string
	controllerServiceAccountNamespace string
)

func init() {
	flag.StringVar(&controllerServiceAccountName, "controller-service-account", "multi-network-controller-service-account", "Name of the service account of the multi-network controller")
	flag.StringVar(&controllerServiceAccountNamespace, "controller-namespace", "default", "Namespace of the service account of the multi-network controller")
}

func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Multi-Network API E2E Suite")
}

var _ = BeforeSuite(func() {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	configOverrides := &clientcmd.ConfigOverrides{}
	kubeConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, configOverrides)

	config, err := kubeConfig.ClientConfig()
	Expect(err).NotTo(HaveOccurred(), "failed to load kubeconfig")

	kubeClient, err = kubernetes.NewForConfig(config)
	Expect(err).NotTo(HaveOccurred(), "failed to create kube client")

	dynamicClient, err = dynamic.NewForConfig(config)
	Expect(err).NotTo(HaveOccurred(), "failed to create dynamic client")

	apiextensionsClient, err = apiextensionsclientset.NewForConfig(config)
	Expect(err).NotTo(HaveOccurred(), "failed to create apiextensions client")

	multinetworkClient, err = multinetworkclient.NewForConfig(config)
	Expect(err).NotTo(HaveOccurred(), "failed to create multinetwork client")
})
