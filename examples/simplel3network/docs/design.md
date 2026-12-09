# Reference Implementation for PodNetworkKind API

Authors: [@jingjli-goog](https://github.com/jingjli-goog)

## Overview

This document proposes a Proof of Concept (PoC) reference implementation for secondary pod networks in a Kubernetes cluster. The PoC has two primary goals:

1. **Kubernetes Network Driver (DraNet) Secondary Network Implementation:** Introduce a Dynamic Resource Allocation (DRA) secondary network implementation (`SimpleL3Network`) consistent with the Kubernetes Network Driver (KND) model and its reference implementation, DraNet ([arXiv:2506.23628](https://arxiv.org/abs/2506.23628)). In the KND model, network resources—whether physical NICs, virtual interfaces, or logical networks—are exposed as first-class schedulable Kubernetes resources via **DRA** (`resource.k8s.io/v1`), prepared ahead of pod startup via Kubelet's push-based `NodePrepareResources` hook, and attached to pod network namespaces via composable **Node Resource Interface (NRI)** runtime hooks. This architecture operates independently alongside the cluster's default CNI plugin without CNI meta-plugins (such as Multus), sequential CNI chaining, or container-scoped Device Plugins.
2. **`PodNetworkKind` API Integration & Conformance:** Build directly on the upstream [`PodNetworkKind` API](https://github.com/kubernetes-sigs/multi-network-api) (`multinetwork.networking.x-k8s.io/v1alpha1`, [design doc](https://github.com/kubernetes-sigs/multi-network-api/blob/main/docs/pod-network-kind.md) and [API PR #7](https://github.com/kubernetes-sigs/multi-network-api/pull/7)) and satisfy all `PodNetworkKind` requirements for resource categorization, `ResourceSlice` attribute advertisement, `ResourceClaim` network selection, and standardized `ResourceClaim` device status reporting ([KEP-4817](https://github.com/kubernetes/enhancements/blob/master/keps/sig-node/4817-resource-claim-device-status/README.md)).

In this design, a cluster-scoped Custom Resource Definition called `SimpleL3Network` defines a secondary L3 pod network backed by a secondary host network interface (`eth-a`) on participating nodes, while the cluster's default CNI (`kindnet`) continues managing primary pod networking (`eth0`):

- Cluster administrators install a `PodNetworkKind` object referencing the `SimpleL3Network` Group/Kind. The upstream [`multi-network-controller`](https://github.com/kubernetes-sigs/multi-network) reconciles `PodNetworkKind` status (`ImplementationTypeReady`), and the `PodNetworkKind` specification also defines deletion protection via the `multinetwork.networking.x-k8s.io/pod-network-kind-protection` finalizer *(note: the initial `multi-network-controller` implementation enforces CRD/discovery existence and `TypeConflict`, while finalizer-based deletion protection is tracked as follow-up work upstream)*.
- A DraNet-style node daemon (`simplel3network.example.com`) runs as a DaemonSet on each node, combining a host network inventory watcher (`netdb`), a DRA kubelet plugin, and an NRI runtime plugin to advertise `SimpleL3Network` attachments via `ResourceSlices`, prepare claims during `NodePrepareResources`, attach `veth` interfaces into pod network namespaces during `RunPodSandbox`, program L3 host and pod routes over the secondary interface, and report attachment metadata in `ResourceClaim` device status.

## Specs

### PodNetworkKind Registration

`PodNetworkKind` (`multinetwork.networking.x-k8s.io/v1alpha1`) is a cluster-scoped resource installed by the cluster administrator together with a pod network implementation to register an implementation-defined resource type (by API `group` and `kind`) as a Kubernetes-recognized pod network kind:

```yaml
apiVersion: multinetwork.networking.x-k8s.io/v1alpha1
kind: PodNetworkKind
metadata:
  name: simplel3network
  finalizers:
  - multinetwork.networking.x-k8s.io/pod-network-kind-protection
spec:
  implementationType:
    group: simplel3network.example.com
    kind: SimpleL3Network
status:
  conditions:
  - type: ImplementationTypeReady
    status: "True"
    reason: Compliant
    message: "The resource type referenced by implementationType exists and is ready."
    lastTransitionTime: "2026-11-09T00:00:00Z"
```

Key `PodNetworkKind` lifecycle rules enforced by CRD CEL validation and `multi-network-controller` ([`docs/pod-network-kind.md#implementation`](https://github.com/kubernetes-sigs/multi-network-api/blob/main/docs/pod-network-kind.md#implementation), [`apis/v1alpha1/types.go`](https://github.com/kubernetes-sigs/multi-network-api/blob/main/apis/v1alpha1/types.go)):

- **Immutability:** `spec.implementationType` is immutable once created (enforced via CEL `self == oldSelf`).
- **1:1 Group/Kind Uniqueness:** Multiple `PodNetworkKind` objects cannot validly reference the same Group/Kind; any newer duplicate receives `ImplementationTypeReady=False` with reason `TypeConflict`.
- **Deletion Protection (Spec vs. Current Controller):** The `PodNetworkKind` spec defines `multinetwork.networking.x-k8s.io/pod-network-kind-protection` to block deletion while any `SimpleL3Network` object exists in the cluster. The current `multi-network-controller` reconciles `ResourceTypeNotFound` and `TypeConflict` and does not yet attach the deletion-protection finalizer.
- **Optional `default` Singleton:** A cluster administrator may alternatively name this `PodNetworkKind` `default` (`metadata.name: default`) so higher-level ecosystem APIs or generic `DeviceClasses` can resolve unqualified network references to `SimpleL3Network` ([`docs/pod-network-kind.md#default-podnetworkkind`](https://github.com/kubernetes-sigs/multi-network-api/blob/main/docs/pod-network-kind.md#default-podnetworkkind)). Because of the 1:1 `ImplementationType` uniqueness rule, a cluster installs either `simplel3network` or `default` for `SimpleL3Network`, not both simultaneously.

### SimpleL3Network CRD

`SimpleL3Network` is a cluster-scoped Custom Resource in the implementation-owned group `simplel3network.example.com/v1alpha1` representing a secondary L3 pod network that workloads can attach to.

As an explicit `PodNetworkKind` requirement, the `SimpleL3Network` CRD **must** register under the `podnetworks` category (`spec.names.categories: ["podnetworks"]`), as specified in [`docs/pod-network-kind.md#resource-category`](https://github.com/kubernetes-sigs/multi-network-api/blob/main/docs/pod-network-kind.md#resource-category) and [`apis/v1alpha1/categories.go`](https://github.com/kubernetes-sigs/multi-network-api/blob/main/apis/v1alpha1/categories.go) (`var Categories = []string{"podnetworks"}`), and validated by [`PodNetworkKind` Conformance Tests](https://github.com/kubernetes-sigs/multi-network-api/blob/main/docs/pod-network-kind.md#conformance-tests). This allows users to list all pod networks across implementations via `kubectl get podnetworks`.

#### Go API Definition

```go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=sl3n,categories=podnetworks

// SimpleL3Network represents a logical secondary L3 network in a Kubernetes cluster.
type SimpleL3Network struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   SimpleL3NetworkSpec   `json:"spec"`
	Status SimpleL3NetworkStatus `json:"status,omitempty"`
}

// SimpleL3NetworkSpec contains the desired configuration for a SimpleL3Network.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type SimpleL3NetworkSpec struct {
	// NodeInterfaceName is the name of the node's secondary host network interface
	// (e.g., "eth-a") that connects the node to this SimpleL3Network.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^[^\s/:]+$`
	// +kubebuilder:validation:XValidation:rule="self != '.' && self != '..'",message="nodeInterfaceName must not be '.' or '..'"
	NodeInterfaceName string `json:"nodeInterfaceName"`

	// Subnet is the required IPv4 CIDR (e.g., "192.168.1.0/24", prefix length /16 to /32)
	// for pods on this secondary L3 network. It is used to install pod-side subnet routes
	// over the secondary interface (preserving the pod's default route on eth0), install
	// host POSTROUTING NAT exemptions, validate manual claim IPs, and serve as a fallback
	// pool when a ResourceClaim omits explicit manual IP parameters (such as in generic
	// upstream conformance tests).
	// +kubebuilder:validation:MinLength=7
	// +kubebuilder:validation:MaxLength=18
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 4 && cidr(self).prefixLength() >= 16 && cidr(self).ip().isGlobalUnicast()",message="subnet must be a valid global-unicast IPv4 CIDR with prefix length /16 to /32"
	Subnet string `json:"subnet"`
}

// SimpleL3NetworkStatus reports the observed state of the SimpleL3Network.
type SimpleL3NetworkStatus struct {
	// Conditions describe the current state of the SimpleL3Network.
	// Known condition types: "Ready".
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=5
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}
```

#### CRD Category & Sample Network Manifest

```yaml
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: simplel3networks.simplel3network.example.com
spec:
  group: simplel3network.example.com
  scope: Cluster
  names:
    kind: SimpleL3Network
    listKind: SimpleL3NetworkList
    plural: simplel3networks
    singular: simplel3network
    shortNames:
    - sl3n
    categories:
    - podnetworks
  versions:
  - name: v1alpha1
    served: true
    storage: true
    subresources:
      status: {}
    schema:
      openAPIV3Schema:
        # ... generated schema ...
---
apiVersion: simplel3network.example.com/v1alpha1
kind: SimpleL3Network
metadata:
  name: blue-network
spec:
  nodeInterfaceName: eth-a
  subnet: 192.168.1.0/24
```

### DeviceClass and ResourceClaim Selection

Cluster administrators define a `DeviceClass` targeting the `PodNetworkKind`:

```yaml
apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata:
  name: simple-l3-net-deviceclass
spec:
  selectors:
  - cel:
      expression: device.attributes["multinetwork.networking.x-k8s.io"].podNetworkKind == "simplel3network"
```

A workload requests attachment to a specific `SimpleL3Network` (`blue-network`) using a `ResourceClaim` with a CEL selector on the standard `multinetwork.networking.x-k8s.io/podNetwork` attribute and passes manual IP configuration via `spec.devices.config[].opaque`:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: blue-network-claim
  namespace: default
spec:
  devices:
    requests:
    - name: network-request
      exactly:
        deviceClassName: simple-l3-net-deviceclass
        selectors:
        - cel:
            expression: device.attributes["multinetwork.networking.x-k8s.io"].podNetwork == "blue-network"
    config:
    - requests:
      - network-request
      opaque:
        driver: simplel3network.example.com
        parameters:
          apiVersion: simplel3network.example.com/v1alpha1
          kind: SimpleL3NetworkClaimParameters
          ips:
          - 192.168.1.10/32
          interfaceName: net1
```

In this PoC, each pod attachment uses a single global-unicast IPv4 `/32` address assigned manually via `config[].opaque.parameters.ips` (validated to fall within `SimpleL3Network.spec.subnet` and pushed directly to the driver during Kubelet's `NodePrepareResources` hook). `SimpleL3Network` claims are strictly **1:1 Pod-to-Claim** (each pod uses its own `ResourceClaim` or `ResourceClaimTemplate`). If `opaque` parameters are omitted—for example, when running generic upstream `PodNetworkKind` conformance tests that create `ResourceClaims` using only standard CEL selectors—the driver falls back to best-effort node-seeded IP allocation from `SimpleL3Network.spec.subnet` and a default secondary pod interface name (`net1`). Cluster-wide automated IPAM is covered in the Appendix.

## Cluster

This PoC runs on a multi-node **Kind** (`kind.x-k8s.io/v1alpha4`) cluster hosted on a Linux machine:

- **Node Topology:** One control-plane node and two worker nodes (`kind-worker`, `kind-worker2`). `SimpleL3Network` can bind either to the node's primary interface (`eth0`) or to an attached secondary bridge interface (`eth-a`) on the worker containers. In this PoC, we bind it to the node's secondary interface.
- **Default Network Configuration (`kindnet` CNI on `eth0`):**
  - Kind deploys **`kindnet`** (`kindnetd` DaemonSet in `kube-system`, configured via `/etc/cni/net.d/10-kindnet.conflist` with CNI `ptp` + `host-local` IPAM) by default (`disableDefaultCNI: false`).
  - Each Kind node container's primary interface (`eth0`) is attached to the default `kind` Docker bridge (`172.18.0.0/16`).
  - `kube-controller-manager` assigns per-node primary pod CIDRs from `networking.podSubnet` (`10.244.0.0/16`, e.g., `10.244.1.0/24` on `kind-worker` and `10.244.2.0/24` on `kind-worker2`).
  - For every pod, `kindnet` creates the primary `eth0` interface in the pod network namespace, assigns an IP from `10.244.x.0/24`, installs the pod's default route (`0.0.0.0/0` via `eth0`), and maintains cross-node routes for `10.244.0.0/16` over node `eth0`. All Kubernetes API, DNS, and default cluster traffic uses `eth0`.
- **Secondary Node Interface Setup (`eth-a`):**
  - A second Docker bridge network (`docker network create --driver=bridge --subnet=10.1.1.0/24 mn-secondary-net`) is created on the Linux host and connected to each worker node container as `eth-a` (e.g., `10.1.1.4/24` on `kind-worker`, `10.1.1.5/24` on `kind-worker2`) **without** installing a default gateway on `eth-a`.
  - Disjoint IP address ranges prevent any routing overlap between primary and secondary networks:

| Plane | Interface | CIDR | Managed By |
| :--- | :--- | :--- | :--- |
| Primary Node Underlay | Node `eth0` | `172.18.0.0/16` | Docker (`kind` bridge) |
| Primary Pod Network (Default) | Pod `eth0` | `10.244.0.0/16` | `kindnet` CNI |
| Cluster Services | Virtual IP | `10.96.0.0/12` | `kube-proxy` |
| Secondary Node Underlay | Node `eth-a` | `10.1.1.0/24` | Docker (`mn-secondary-net` bridge) |
| Secondary Pod Network (`blue-network`) | Pod `net1` | `192.168.1.0/24` | `SimpleL3Network` DraNet Driver |

- **Kubernetes & Container Runtime Settings:**
  - Kubernetes 1.35+ (`resource.k8s.io/v1` GA; upstream `multi-network-api` targets `k8s.io/api v0.37`).
  - Feature gates enabled on control-plane and kubelet components:
    - `DynamicResourceAllocation: true`
    - `DRAResourceClaimDeviceStatus: true` (enables `ResourceClaim.status.devices[]` for `data.podNetwork` and `networkData`)
    - `DRAConsumableCapacity: true` (enables `allowMultipleAllocations: true` so multiple pods on the same node can share a `SimpleL3Network` device, and supports `capacity` in the IPAM Appendix)
  - Containerd NRI enabled on all nodes via `containerdConfigPatches` (`[plugins."io.containerd.nri.v1.nri"] disable = false`).

## SimpleL3Network DraNet Driver

In accordance with the **Kubernetes Network Driver (KND) / DraNet** architecture ([arXiv:2506.23628](https://arxiv.org/abs/2506.23628)), `SimpleL3Network` separates resource scheduling and slow preparation (via DRA) from fast container sandbox attachment (via NRI), operating completely alongside `kindnet` without CNI chaining. While upstream [`kubernetes-sigs/dranet`](https://github.com/kubernetes-sigs/dranet) primarily moves dedicated physical or RDMA NICs exclusively into pod namespaces, the KND paper explicitly generalizes the same DRA + NRI model to virtual and logical network attachments; `SimpleL3Network` applies this pattern to shared L3 `veth` attachments multiplexed over the node's secondary interface (`eth-a`).

A single node-level DaemonSet binary (`simplel3network-driver`, driver name `simplel3network.example.com`) integrates three subsystems:

```mermaid
flowchart LR
  subgraph ControlPlane["Kubernetes Control Plane"]
    PNK["PodNetworkKind (simplel3network)"]
    SL3["SimpleL3Network (blue-network)"]
    MNC["multi-network-controller"]
    RS["ResourceSlice (resource.k8s.io/v1)"]
    RC["ResourceClaim (spec + status.devices)"]
    MNC -->|"Reconciles status & finalizer"| PNK
  end

  subgraph Node["Worker Node (kindnet on eth0 + simplel3network-driver on eth-a)"]
    INV["Host Inventory & Informers (netdb)"]
    DRA["DRA Kubelet Plugin (NodePrepareResources)"]
    NRI["NRI Runtime Plugin (RunPodSandbox)"]
    NET["Linux Netlink (eth-a, veth net1, L3 routes)"]

    INV -->|"Publishes devices"| RS
    DRA -->|"Pushes & caches claim config"| NRI
    NRI -->|"Attaches net1 & routes"| NET
    NRI -->|"Updates data.podNetwork & networkData"| RC
  end

  PNK --> INV
  SL3 --> INV
  RC --> DRA
```

1. **Discovery — Host Network Inventory & CRD Watcher (`netdb`):**
   - Continuously monitors node network interfaces via netlink (interface names, UP state, IPv4 addresses, MTU) and watches `PodNetworkKind`, `SimpleL3Network`, `ResourceSlice`, and `ResourceClaim` objects.
   - Matches local secondary interfaces against `SimpleL3Network.spec.nodeInterfaceName` when the corresponding `PodNetworkKind` has `ImplementationTypeReady=True`.
2. **Preparation — DRA Kubelet Plugin (`kubeletplugin`):**
   - Publishes node-scoped `ResourceSlice` objects advertising available `SimpleL3Network` devices with standard `PodNetworkKind` attributes.
   - Implements Kubelet's `NodePrepareResources` (`PrepareResourceClaims`) and `NodeUnprepareResources` (`UnprepareResourceClaims`) gRPC hooks. Following DraNet's push model, `NodePrepareResources` enforces 1:1 Pod-to-Claim ownership via `claim.status.reservedFor` (filtering `APIGroup == "" && Resource == "pods"`), validates the allocated `ResourceClaim`, extracts embedded `opaque` parameters (`ips`, `interfaceName`), and stores the prepared per-pod device configuration locally **before** the container runtime starts the sandbox, keeping API lookups and slow validation out of the time-sensitive runtime hook.
3. **Attachment & Configuration — NRI Runtime Plugin (`containerd/nri`):**
   - Subscribes to containerd's `RunPodSandbox`, `StopPodSandbox`, `RemovePodSandbox`, and `Synchronize` lifecycle hooks.
   - During pod startup, `containerd` first executes `kindnet` (CNI) to configure `eth0` and the pod's default route, and then invokes NRI `RunPodSandbox`. Our NRI handler looks up the pre-cached configuration for the Pod UID, creates the secondary `veth` pair (`net1` inside the pod netns ↔ deterministic `sl3<12-hex>` in the host root netns), configures secondary IP and subnet routes without disturbing `eth0`, and asynchronously updates `ResourceClaim.status.devices[]`.

### Network Identification and Discovery

A node advertises connectivity to a `SimpleL3Network` when two conditions hold:

1. A `PodNetworkKind` object referencing `simplel3network.example.com` / `SimpleL3Network` exists and has `ImplementationTypeReady=True`.
2. The node has an operational secondary network interface matching `SimpleL3Network.spec.nodeInterfaceName` (`eth-a`) with an assigned IPv4 address (e.g., `10.1.1.4`).

### DRA Resource Management and Conformance Attributes

Upon discovering `eth-a` for `blue-network`, the driver publishes a `ResourceSlice` (`resource.k8s.io/v1`):

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceSlice
metadata:
  name: kind-worker-simplel3network
spec:
  driver: simplel3network.example.com
  nodeName: kind-worker
  pool:
    name: kind-worker
    generation: 1
    resourceSliceCount: 1
  devices:
  - name: blue-network
    allowMultipleAllocations: true
    attributes:
      multinetwork.networking.x-k8s.io/podNetworkKind:
        string: simplel3network
      multinetwork.networking.x-k8s.io/podNetwork:
        string: blue-network
      simplel3network.example.com/interfaceName:
        string: eth-a
      simplel3network.example.com/nodeIPv4:
        string: 10.1.1.4
```

Explicit `PodNetworkKind` device attribute requirements ([`docs/pod-network-kind.md#resource-attributes`](https://github.com/kubernetes-sigs/multi-network-api/blob/main/docs/pod-network-kind.md#resource-attributes), [`apis/v1alpha1/attributes.go`](https://github.com/kubernetes-sigs/multi-network-api/blob/main/apis/v1alpha1/attributes.go)):

- `devices[].name` must be a valid RFC 1123 **DNS label** (max 63 chars, `[a-z0-9-]`, no dots), whereas `SimpleL3Network.metadata.name` is a DNS subdomain (up to 253 chars, dots allowed). `pkg/inventory` uses `sl3n.Name` verbatim when it is already a valid DNS label, and otherwise derives a sanitized DNS label with a short deterministic hash suffix while keeping the verbatim `sl3n.Name` in `multinetwork.networking.x-k8s.io/podNetwork`.
- `multinetwork.networking.x-k8s.io/podNetworkKind` **must** reference the `PodNetworkKind` object name (`simplel3network`, or `default` if named `default`).
- `multinetwork.networking.x-k8s.io/podNetwork` **must** reference the `SimpleL3Network` object name (`blue-network`).
- `multinetwork.networking.x-k8s.io/podNetworkNamespace` **must not** be set because `SimpleL3Network` is cluster-scoped.
- `allowMultipleAllocations: true` enables multiple pods on `kind-worker` to concurrently allocate virtual attachments on `blue-network`.
- `simplel3network.example.com/nodeIPv4` publishes the node's secondary interface IP (`10.1.1.4`) so peer nodes can program cross-node routes over `eth-a`.

Once the pod's secondary interface is attached during `RunPodSandbox`, the driver updates `ResourceClaim.status.devices[]` per [`docs/pod-network-kind.md#identification-of-a-pod-network`](https://github.com/kubernetes-sigs/multi-network-api/blob/main/docs/pod-network-kind.md#identification-of-a-pod-network) and [`apis/v1alpha1/types.go`](https://github.com/kubernetes-sigs/multi-network-api/blob/main/apis/v1alpha1/types.go) (`DeviceStatus`):

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: blue-network-claim
  namespace: default
spec:
  devices:
    requests:
    - name: network-request
      exactly:
        deviceClassName: simple-l3-net-deviceclass
        selectors:
        - cel:
            expression: device.attributes["multinetwork.networking.x-k8s.io"].podNetwork == "blue-network"
    config:
    - requests:
      - network-request
      opaque:
        driver: simplel3network.example.com
        parameters:
          apiVersion: simplel3network.example.com/v1alpha1
          kind: SimpleL3NetworkClaimParameters
          ips:
          - 192.168.1.10/32
          interfaceName: net1
status:
  allocation:
    devices:
      results:
      - request: network-request
        driver: simplel3network.example.com
        pool: kind-worker
        device: blue-network
        shareID: 8e7acdf9-0290-4ecd-a801-a654b021d2b7
  devices:
  - driver: simplel3network.example.com
    pool: kind-worker
    device: blue-network
    shareID: 8e7acdf9-0290-4ecd-a801-a654b021d2b7
    data:
      podNetwork:
        kind: simplel3network
        name: blue-network
    networkData:
      interfaceName: net1
      ips:
      - 192.168.1.10/32
      hardwareAddress: 5a:9f:d8:84:fb:51
```

Explicit `ResourceClaim` status requirements:

- Every `(driver, pool, device, shareID)` tuple in `status.devices[]` matches `status.allocation.devices.results[]`.
- `status.devices[].data` serializes `v1alpha1.DeviceStatus` (`{"podNetwork": {"kind": "simplel3network", "name": "blue-network"}}`), omitting `namespace` because `SimpleL3Network` is cluster-scoped.
- `status.devices[].networkData` reports the **pod-side** secondary interface name (`net1`), assigned `ips`, and MAC `hardwareAddress`.

### Pod Network Programming (Secondary Interface Coexistence)

Because every pod already has `eth0` and a `0.0.0.0/0` default route configured by `kindnet`, secondary network programming must steer **only** `SimpleL3Network` traffic through `net1` and `eth-a` without interfering with `eth0` or getting SNAT-masqueraded by the default CNI:

1. **Pod Network Namespace Configuration (NRI `RunPodSandbox`):**
   - Create a `veth` pair: move one end into the pod's network namespace as `net1` (avoiding `eth0`, which belongs to `kindnet`), and keep the host peer (`sl3<12-hex>`, e.g., `sl3a1b2c3d4e5f6`) in the node's root network namespace.
   - Inside the pod network namespace:
     - Bring `net1` up and assign the secondary IP (`192.168.1.10/32`).
     - **Never** modify the pod's default route (`0.0.0.0/0` remains on `eth0`).
     - Install a link-scoped next-hop route (`169.254.1.1/32 dev net1 scope link`) and a subnet route for `SimpleL3Network` (`192.168.1.0/24 via 169.254.1.1 dev net1`), while configuring `net.ipv4.conf.<hostVeth>.proxy_arp=1` and `net.ipv4.neigh.<hostVeth>.proxy_delay=0` on the host `veth` so ARP resolution for `169.254.1.1` succeeds immediately without Linux's random proxy-ARP delay (assuming a default route exists on the host's `eth0`; in air-gapped hosts without a default route, assign `169.254.1.1/32` or a static neighbor entry).
2. **Host Root Namespace Routing & Sysctl Configuration:**
   - Note that host `veth` peers (`sl3*`) are **not** enslaved to a Linux bridge.
   - Bring `<hostVeth>` up and install a local `/32` link-scoped route (`192.168.1.10/32 dev <hostVeth> scope link`, i.e., `RT_SCOPE_LINK` matching Calico and CNI `ptp`).
   - Cross-node peer routes: each node's driver watches `ResourceClaim` status updates and `ResourceSlice` objects. When a remote pod on `kind-worker2` (`simplel3network.example.com/nodeIPv4: "10.1.1.5"` on device `blue-network`) reports `data.podNetwork == {kind: "simplel3network", name: "blue-network"}` with `networkData.ips: ["192.168.1.26/32"]`, `kind-worker` installs `192.168.1.26/32 via 10.1.1.5 dev eth-a proto 100` (and removes it upon claim deletion/deallocation).
   - Enable IPv4 forwarding and relax reverse-path filtering globally (`conf.all.rp_filter`, since Linux evaluates `max(all, iface)`) as well as on `eth-a` and host `veth` interfaces:

```bash
sysctl -w net.ipv4.ip_forward=1
sysctl -w net.ipv4.conf.all.rp_filter=0
sysctl -w net.ipv4.conf.eth-a.rp_filter=0
sysctl -w net.ipv4.conf.sl3a1b2c3d4e5f6.rp_filter=0
sysctl -w net.ipv4.conf.sl3a1b2c3d4e5f6.proxy_arp=1
sysctl -w net.ipv4.neigh.sl3a1b2c3d4e5f6.proxy_delay=0
```

   - **Default CNI Masquerade Exemption:** Default CNIs such as `kindnet` (`KIND-MASQ-AGENT` in `nat POSTROUTING`, typically via `iptables-nft` on Kubernetes 1.35+ `kindest/node` images) masquerade (SNAT) outbound packets whose destination falls outside the primary `podSubnet` (`10.244.0.0/16`). Without an exemption, cross-node packets from `192.168.1.10` to `192.168.1.26` exiting `eth-a` would be SNATed to `kind-worker`'s underlay IP (`10.1.1.4`). The `SimpleL3Network` driver therefore detects the active `iptables` backend (`iptables-nft` vs `iptables-legacy`, preferring the backend hosting `KIND-MASQ-AGENT`) and ensures an early `RETURN` rule in `nat POSTROUTING` for secondary-subnet traffic (`-s 192.168.1.0/24 -d 192.168.1.0/24 -j RETURN`), preserving pod source IPs end-to-end.

#### Routing Table Summary Example

Consider `kind-worker` (`eth0: 172.18.0.2`, secondary `eth-a: 10.1.1.4`) running `pod-a1` (`net1: 192.168.1.10/32`, host peer `sl3a1b2c3d4e5f6`) and `pod-a2` (`net1: 192.168.1.11/32`, host peer `sl3b2c3d4e5f601`), and `kind-worker2` (`eth0: 172.18.0.3`, secondary `eth-a: 10.1.1.5`) running `pod-b1` (`net1: 192.168.1.26/32`).

Inside `pod-a1`, the routing table keeps default traffic on `eth0` and directs `blue-network` traffic to `net1`:

```bash
default via 10.244.1.1 dev eth0
169.254.1.1 dev net1 scope link
192.168.1.0/24 via 169.254.1.1 dev net1
```

In `kind-worker`'s root namespace, the secondary network routes (alongside `kindnet`'s `10.244.x.0/24` routes on `eth0`) are:

```bash
192.168.1.26/32 via 10.1.1.5 dev eth-a proto 100
192.168.1.10/32 dev sl3a1b2c3d4e5f6 scope link
192.168.1.11/32 dev sl3b2c3d4e5f601 scope link
```

- The first route forwards cross-node packets for `pod-b1` over the secondary host interface `eth-a` (tagged with custom route protocol `100` so `PeerRouter` can garbage-collect stale kernel routes after DaemonSet restarts).
- The two `scope link` routes handle intra-node pod-to-pod traffic (`pod-a1` ↔ `pod-a2`) and ingress packets arriving on `eth-a` from `kind-worker2`. *(If host `veth` peers were instead connected to a virtual bridge `brdg0`, those two routes would be `192.168.1.10/32 dev brdg0 proto kernel scope link` and `192.168.1.11/32 dev brdg0 proto kernel scope link`.)*

### Operation Sequences

```mermaid
sequenceDiagram
  actor Admin as Cluster Admin / User
  participant API as K8s API Server
  participant MNC as multi-network-controller
  participant Sched as K8s Scheduler
  participant CNI as kindnet CNI (eth0)
  participant Driver as SimpleL3Network DraNet Driver (eth-a)

  Admin->>API: 1. Install SimpleL3Network CRD, PodNetworkKind, DeviceClass
  MNC->>API: 2. Verify CRD & set ImplementationTypeReady=True on PodNetworkKind
  Admin->>API: 3. Create SimpleL3Network "blue-network" (nodeInterfaceName: eth-a, subnet: 192.168.1.0/24)
  Driver->>API: 4. Detect eth-a & publish ResourceSlice (podNetworkKind, podNetwork)
  Admin->>API: 5. Create ResourceClaim (CEL + manual IP) & Pod
  Sched->>API: 6. Match DeviceClass + CEL, allocate claim to kind-worker
  Driver->>Driver: 7. DRA NodePrepareResources validates & caches claim config
  CNI->>CNI: 8. Configure primary pod eth0 & default route (10.244.x.y)
  Driver->>Driver: 9. NRI RunPodSandbox attaches secondary veth (net1) & L3 routes
  Driver->>API: 10. Update ResourceClaim status (data.podNetwork + networkData)
```

Detailed step-by-step sequence:

1. **(Cluster Admin)** Deploys the Kind cluster (with `kindnet` on `eth0` and secondary bridge `eth-a` on workers), installs the `PodNetworkKind` CRD, `multi-network-controller`, `SimpleL3Network` CRD (with `categories: [podnetworks]`), and `simplel3network-driver` DaemonSet, and creates `PodNetworkKind` + `DeviceClass`:

```yaml
apiVersion: multinetwork.networking.x-k8s.io/v1alpha1
kind: PodNetworkKind
metadata:
  name: simplel3network
spec:
  implementationType:
    group: simplel3network.example.com
    kind: SimpleL3Network
---
apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata:
  name: simple-l3-net-deviceclass
spec:
  selectors:
  - cel:
      expression: device.attributes["multinetwork.networking.x-k8s.io"].podNetworkKind == "simplel3network"
```

2. **(`multi-network-controller`)** Verifies that `simplel3networks.simplel3network.example.com` exists with no conflicting `PodNetworkKind` and sets `ImplementationTypeReady=True` (`reason: Compliant`). *(When upstream adds `pod-network-kind-protection` finalizer support, optional supplemental RBAC grants `list`/`watch` on `simplel3networks`.)*
3. **(User / Admin)** Creates a `SimpleL3Network` resource bound to `eth-a`:

```yaml
apiVersion: simplel3network.example.com/v1alpha1
kind: SimpleL3Network
metadata:
  name: blue-network
spec:
  nodeInterfaceName: eth-a
  subnet: 192.168.1.0/24
```

4. **(`SimpleL3Network` DraNet Driver)** Detects secondary interface `eth-a` (`10.1.1.4`) on `kind-worker1`, installs the `POSTROUTING` masquerade exemption and sysctls for `eth-a`, and publishes the node `ResourceSlice`:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceSlice
metadata:
  name: kind-worker1-simplel3network
spec:
  driver: simplel3network.example.com
  nodeName: kind-worker1
  pool:
    name: kind-worker1
    generation: 1
    resourceSliceCount: 1
  devices:
  - name: blue-network
    allowMultipleAllocations: true
    attributes:
      multinetwork.networking.x-k8s.io/podNetworkKind:
        string: simplel3network
      multinetwork.networking.x-k8s.io/podNetwork:
        string: blue-network
      simplel3network.example.com/interfaceName:
        string: eth-a
      simplel3network.example.com/nodeIPv4:
        string: 10.1.1.4
```

5. **(User)** Creates a `ResourceClaim` selecting `blue-network` with manual IP `192.168.1.10/32` and a `Pod` referencing the claim:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: blue-network-claim
  namespace: default
spec:
  devices:
    requests:
    - name: network-request
      exactly:
        deviceClassName: simple-l3-net-deviceclass
        selectors:
        - cel:
            expression: device.attributes["multinetwork.networking.x-k8s.io"].podNetwork == "blue-network"
    config:
    - requests:
      - network-request
      opaque:
        driver: simplel3network.example.com
        parameters:
          apiVersion: simplel3network.example.com/v1alpha1
          kind: SimpleL3NetworkClaimParameters
          ips:
          - 192.168.1.10/32
          interfaceName: net1
---
apiVersion: v1
kind: Pod
metadata:
  name: work-pod
  namespace: default
spec:
  containers:
  - name: network-service
    image: us-docker.pkg.dev/google-samples/containers/gke/whereami:v1.2.20
    resources:
      claims:
      - name: claim-for-podnetwork
  resourceClaims:
  - name: claim-for-podnetwork
    resourceClaimName: blue-network-claim
```

6. **(Kubernetes Scheduler)** Matches `blue-network-claim` against `kind-worker1-simplel3network` via `simple-l3-net-deviceclass` and the CEL selector, records the allocation in `ResourceClaim.status.allocation`, and schedules `work-pod` onto `kind-worker1`.
7. **(Kubelet + `kindnet` + DraNet Driver)**
   - Kubelet calls `NodePrepareResources` on `simplel3network-driver`, which validates and caches the claim config for `work-pod`'s UID.
   - Containerd creates the pod sandbox network namespace, invokes `kindnet` CNI to set up primary `eth0` (`10.244.1.x`) and `0.0.0.0/0`, and then invokes NRI `RunPodSandbox` on `simplel3network-driver`.
   - `simplel3network-driver` creates the secondary `veth` pair (`net1` ↔ `inf-a1`), configures `192.168.1.10/32` and `192.168.1.0/24` routes on `net1` plus `192.168.1.10/32 dev inf-a1 scope host` in the root namespace, and updates `ResourceClaim.status.devices[]` (`data.podNetwork` and `networkData`). Peer worker nodes observe the `ResourceClaim` status and program `192.168.1.10/32 via 10.1.1.4 dev eth-a`.

## Service and Gateway API Roadmap

Native Kubernetes `Service` and Gateway API resources currently operate only on the primary cluster network. Supporting `Service` or Gateway traffic on `SimpleL3Network` is **out of scope** for this PoC, so we outline only the technical roadmap enabled by `PodNetworkKind`:

### Conceptual Ecosystem Network Reference

As illustrated in [`docs/pod-network-kind.md#conceptual-ecosystem-integration`](https://github.com/kubernetes-sigs/multi-network-api/blob/main/docs/pod-network-kind.md#conceptual-ecosystem-integration), higher-level Kubernetes APIs can target a specific secondary network using an inline `(kind, name, namespace)` reference struct ([`v1alpha1.PodNetwork`](https://github.com/kubernetes-sigs/multi-network-api/blob/main/apis/v1alpha1/types.go)), resolving an omitted `kind` to the `default` `PodNetworkKind`. Endpoint controllers can then extract secondary pod IPs directly from `ResourceClaim.status.devices[]` (`data.podNetwork` + `networkData.ips`) without querying `ResourceSlice` objects or understanding `SimpleL3Network` internals.

### Gateway API GEP-3539 (`EndpointSelector`)

Gateway API [GEP-3539](https://github.com/kubernetes-sigs/gateway-api/issues/3539) proposes expanding `backendRefs` to support an `EndpointSelector` resource. Incorporating a `(kind, name, namespace)` pod network selector into `EndpointSelector` allows its controller to select pod endpoints exclusively from `blue-network` via `ResourceClaim` device statuses, confining multi-network enhancements to the `EndpointSelector` controller.

## Validation Criteria

The implementation is considered successful when all of the following pass:

- **`PodNetworkKind` Lifecycle & Category Conformance:**
  - `PodNetworkKind` (`simplel3network`) reaches `ImplementationTypeReady=True` (`reason: Compliant`) via `multi-network-controller` *(note: deletion-protection finalizer checks are gated/deferred until implemented in `upstream/main` `multi-network-controller`)*.
  - `SimpleL3Network` includes `categories: ["podnetworks"]` and `kubectl get podnetworks` lists active `SimpleL3Network` instances.
- **`ResourceSlice` Advertisement Conformance:**
  - Worker nodes with secondary interface `eth-a` publish `resource.k8s.io/v1` `ResourceSlices` whose devices carry `multinetwork.networking.x-k8s.io/podNetworkKind` and `multinetwork.networking.x-k8s.io/podNetwork`, and omit `multinetwork.networking.x-k8s.io/podNetworkNamespace`.
- **Dual-Network Attachment (`eth0` + `net1`):**
  - Pods claiming `SimpleL3Network` via DRA `ResourceClaims` schedule onto worker nodes and receive both their primary `eth0` interface (from `kindnet`) and their secondary `net1` `veth` interface (from `simplel3network-driver` via NRI).
- **`ResourceClaim` Status Observability Conformance:**
  - `ResourceClaim.status.devices[]` reports `data.podNetwork` (`{kind: "simplel3network", name: "blue-network"}`) matching `sigs.k8s.io/multi-network-api/apis/v1alpha1.DeviceStatus`, alongside `networkData` (`interfaceName: "net1"`, `ips`, `hardwareAddress`).
  - Upstream `kubernetes-sigs/multi-network` conformance tests (`PodNetworkKind Conformance` and `Pod Network Attachment`) pass.
- **Data-Plane Connectivity & Isolation:**
  - Same-node (`pod-a1` ↔ `pod-a2`) and cross-node (`pod-a1` ↔ `pod-b1`) traffic between `192.168.1.x` secondary IPs routes over `net1` and `eth-a` with original pod source IPs preserved (no `kindnet` SNAT).
  - Primary network connectivity (`10.244.x.y` on `eth0`, cluster DNS, and Kubernetes Service VIPs) continues functioning without regression.

## Detailed Design

This section decomposes the `SimpleL3Network` DraNet PoC into concrete Go modules, specifies the public methods and external Kubernetes/runtime APIs implemented by each module, and details how every required action (including status updates, RBAC wiring, `ResourceSlice` publication, NRI sandbox attachment, and cross-node routing) is carried out. *(Service and Gateway API roadmap components are intentionally excluded from this detailed design.)*

### Module Breakdown

The PoC is organized into two deployable binaries built from seven cohesive internal packages:

- **`cmd/simplel3network-driver` (Node DaemonSet):** Runs on every worker node with `hostNetwork: true`, `hostPID: true`, `privileged: true` (required so the node agent can write host `/proc/sys/net/ipv4/*` sysctls, invoke `setns(2)` into pod network namespaces, and program netlink routes and `iptables` masquerade exemptions), and mounts for Kubelet DRA sockets (`/var/lib/kubelet/plugins_registry`, `/var/lib/kubelet/plugins`), containerd's NRI socket (`/var/run/nri`), pod network namespaces (`/var/run/netns`), and local state (`/var/run/simplel3network`).
- **`cmd/simplel3network-controller` (Cluster Deployment, 1 replica):** Reconciles cluster-scoped `SimpleL3Network.status.conditions` (`Ready`) based on `PodNetworkKind` compliance and node `ResourceSlice` availability, avoiding multi-node status write races.
- **Upstream `multi-network-controller` (deployed unmodified from `kubernetes-sigs/multi-network`):** Exclusively reconciles `PodNetworkKind.status` (`ImplementationTypeReady`) and the `multinetwork.networking.x-k8s.io/pod-network-kind-protection` finalizer.

```mermaid
flowchart TD
  subgraph Binaries["Deployable Binaries"]
    CMD_DRV["cmd/simplel3network-driver (DaemonSet)"]
    CMD_CTL["cmd/simplel3network-controller (Deployment)"]
  end

  subgraph Packages["Go Modules / Packages"]
    API["pkg/apis/v1alpha1 (CRD Types + ClaimParams)"]
    INV["pkg/inventory (netdb: Netlink + CRD Informers)"]
    STORE["pkg/store (PodConfigStore + Fallback IP Pool)"]
    DP["pkg/datapath (veth, netns, Routes, Sysctl, NAT)"]
    PEER["pkg/peerrouter (Cross-Node /32 Route Sync)"]
    DRV["pkg/driver (DRA KubeletPlugin + NRI Plugin)"]
    CTL["pkg/controller (SimpleL3Network Status Reconciler)"]
  end

  CMD_DRV --> DRV
  CMD_CTL --> CTL
  DRV --> INV
  DRV --> STORE
  DRV --> DP
  DRV --> PEER
  DRV --> API
  INV --> API
  PEER --> DP
  PEER --> API
  CTL --> API
```

| Module | Deployment | Responsibility |
| :--- | :--- | :--- |
| `pkg/apis/v1alpha1` | Shared | `SimpleL3Network` CRD types, `SimpleL3NetworkClaimParameters` opaque config parser/validator, driver constants, and generated typed client/informers/listers. |
| `pkg/inventory` | Node DaemonSet | Watches local Linux host interfaces (netlink) + `PodNetworkKind` and `SimpleL3Network` informers; computes the node's live `[]resourceapi.Device` slice. |
| `pkg/store` | Node DaemonSet | Thread-safe, bbolt-backed store persisting prepared per-pod `DeviceConfig` across DRA and NRI hooks and restarts; includes fallback subnet IP assignment. |
| `pkg/datapath` | Node DaemonSet | Encapsulates Linux netlink, pod netns, `veth`, route, sysctl (`ip_forward`, `rp_filter`, `proxy_arp`), and `nat POSTROUTING` masquerade-exemption operations. |
| `pkg/peerrouter` | Node DaemonSet | Watches cluster-wide `ResourceSlices` and `ResourceClaims` to install/remove cross-node `/32` peer pod routes via `eth-a`. |
| `pkg/driver` | Node DaemonSet | Implements Kubernetes `kubeletplugin.DRAPlugin` and containerd NRI `stub` handlers; coordinates `ResourceSlice` publication and `ResourceClaim` status updates. |
| `pkg/controller` | Cluster Deployment | Reconciles `SimpleL3Network.status.conditions` (`Ready`) from `PodNetworkKind` status and active `ResourceSlices`. |

### Module Specifications: Public Methods & Implemented External APIs

#### 1. `pkg/apis/v1alpha1`

Defines the `SimpleL3Network` CRD types (`simplel3network.example.com/v1alpha1`), the opaque claim parameter schema, and shared constants:

- **Constants:**
  - `DriverName = "simplel3network.example.com"`
  - `AttrInterfaceName resourceapi.QualifiedName = "simplel3network.example.com/interfaceName"`
  - `AttrNodeIPv4 resourceapi.QualifiedName = "simplel3network.example.com/nodeIPv4"`
  - `DefaultPodInterfaceName = "net1"`
  - `LinkLocalGatewayIPv4 = "169.254.1.1"`
- **Public Types & Methods:**
  - `SimpleL3Network`, `SimpleL3NetworkList`, `SimpleL3NetworkSpec`, `SimpleL3NetworkStatus` (as defined in the Specs section above).
  - `SimpleL3NetworkClaimParameters` (`TypeMeta`, `IPs []string`, `InterfaceName string`).
  - `ParseAndValidateClaimParameters(raw *runtime.RawExtension) (*SimpleL3NetworkClaimParameters, error)`: Unmarshals `OpaqueDeviceConfiguration.Parameters`, verifies `apiVersion`/`kind` (when set), enforces at most 1 global-unicast IPv4 `/32` address (normalizing bare IPv4s such as `192.168.1.10` to `/32`, rejecting non-`/32`, link-local, loopback, multicast, unspecified, and broadcast addresses), and validates `InterfaceName` (rejecting `"eth0"`, `"lo"`, `.`, `..`, `/`, `:`, whitespace, control characters, and lengths > 15).
  - `AddToScheme(s *runtime.Scheme) error`: Registers `SimpleL3Network` and `SimpleL3NetworkList` into a Kubernetes `runtime.Scheme`.
- **External APIs Implemented:**
  - `k8s.io/apimachinery/pkg/runtime.Object` (`DeepCopyObject() runtime.Object`, `GetObjectKind() schema.ObjectKind`) on `SimpleL3Network` and `SimpleL3NetworkList` (generated via `deepcopy-gen`).
  - `sigs.k8s.io/multi-network-api/apis/v1alpha1` CRD category contract: `+kubebuilder:resource:scope=Cluster,shortName=sl3n,categories=podnetworks` generates `spec.names.categories: ["podnetworks"]` matching [`v1alpha1.Categories`](https://github.com/kubernetes-sigs/multi-network-api/blob/main/apis/v1alpha1/categories.go).

#### 2. `pkg/inventory` (`netdb`)

Discovers host network interfaces and correlates them with `SimpleL3Network` and `PodNetworkKind` objects to build the list of DRA `Device` entries to advertise on the local node.

- **Public Types & Methods:**
  - `NewDB(nodeName string, pnkInformer mnInformers.PodNetworkKindInformer, sl3Informer sl3Informers.SimpleL3NetworkInformer) *DB`: Initializes the inventory database and registers informer event handlers (`AddFunc`, `UpdateFunc`, `DeleteFunc`) that trigger reconciliation.
  - `Run(ctx context.Context) error`: Starts netlink subscriptions (`netlink.LinkSubscribe`, `netlink.AddrSubscribe`) plus a periodic safety resync loop (e.g., every 30s) until `ctx.Done()`; recomputes devices whenever host interfaces, `SimpleL3Network`, or `PodNetworkKind` state changes.
  - `Devices() <-chan []resourceapi.Device`: Returns a read-only channel delivering updated `[]resourceapi.Device` snapshots whenever the node's advertised devices change.
  - `GetNetworkBinding(deviceName string) (NetworkBinding, bool)`: Thread-safe lookup returning the resolved local binding (`PodNetworkName`, `PodNetworkKindName`, `HostInterfaceName`, `NodeIPv4`, `Subnet`, `MTU`) for a given DRA device name.
  - `GetCompliantPodNetworkKind() (string, bool)`: Returns the active `PodNetworkKind.Name` whose `spec.implementationType` matches `{Group: "simplel3network.example.com", Kind: "SimpleL3Network"}` and whose `ImplementationTypeReady` condition is `True`.
  - `RequestRescan()`: Non-blocking trigger requesting an immediate host-interface and CRD rescan.
- **External APIs Implemented:**
  - `k8s.io/client-go/tools/cache.ResourceEventHandler` (registered on `PodNetworkKind` and `SimpleL3Network` shared informers).
  - Satisfies the `sigs.k8s.io/multi-network-api/apis/v1alpha1` device attribute contract by populating [`StandardDeviceAttributePodNetworkKind`](https://github.com/kubernetes-sigs/multi-network-api/blob/main/apis/v1alpha1/attributes.go) and [`StandardDeviceAttributePodNetwork`](https://github.com/kubernetes-sigs/multi-network-api/blob/main/apis/v1alpha1/attributes.go), and explicitly omitting `StandardDeviceAttributePodNetworkNamespace` (cluster-scoped resource).

#### 3. `pkg/store` (`PodConfigStore`)

Decouples Kubelet's DRA preparation lifecycle (`NodePrepareResources` / `NodeUnprepareResources`) from containerd's time-sensitive NRI runtime hooks (`RunPodSandbox` / `StopPodSandbox`), persisting state across DaemonSet restarts (mirroring DraNet's bbolt store).

- **Public Types:**
  - `DeviceConfig`: Captures everything NRI needs with zero API calls—`Claim types.NamespacedName`, `ClaimUID types.UID`, `Pool string`, `DeviceName string`, `ShareID *string`, `PodNetworkKindName string`, `PodNetworkName string`, `HostInterfaceName string`, `HostVethName string`, `PodInterfaceName string`, `PodIP string`, `Subnet string`, `PodMAC string`, `FallbackIP bool`.
  - `PodConfig`: Holds `NetNS string` and `Devices map[string]DeviceConfig` (keyed by `deviceName` + optional `shareID`).
- **Public Methods:**
  - `Open(dbPath string, opts ...Option) (*PodConfigStore, error)`: Opens (or initializes in-memory if `dbPath == ""` for unit tests) the bbolt store at `/var/run/simplel3network/state.db` and restores fallback IP reservations. Supports `WithNodeSeed(nodeName)` to stagger per-node fallback scan starting offsets.
  - `Close() error`: Flushes and closes the backing database (idempotent).
  - `SetDeviceConfig(podUID types.UID, key string, cfg DeviceConfig) error`: Atomically persists a prepared `DeviceConfig` for a pod, releasing any replaced fallback IP on overwrite.
  - `GetPodConfig(podUID types.UID) (PodConfig, bool)`: Retrieves a deep copy of all prepared `DeviceConfig` entries for a starting/stopping pod.
  - `SetPodNetNs(podUID types.UID, netNS string) error`: Records the runtime network namespace path discovered in `RunPodSandbox` / `Synchronize` for pods already tracked in the store (no-op for unrelated pods so `Synchronize` never leaks orphan entries into `state.db`).
  - `GetClaimDevices(claimUID types.UID, claim types.NamespacedName) []DeviceConfig`: Read-only lookup of devices belonging to a claim (matched by `ClaimUID`, falling back to `NamespacedName` only when `claimUID == ""`) so `UnprepareResourceClaims` can detach datapath interfaces before removing persisted state.
  - `DeleteClaim(claimUID types.UID, claim types.NamespacedName) ([]DeviceConfig, error)`: Atomically persists removal of all `DeviceConfig` entries matching `claimUID` (or `NamespacedName` if empty) and returns them so fallback IPs can be released; leaves in-memory state unchanged if bbolt persistence fails.
  - `HasLocalPodIP(networkName string, podIP string) bool`: Reports whether any local pod tracked in the store owns `podIP`, allowing `PeerRouter` to avoid overwriting local host routes on IP conflicts.
  - `AllocateFallbackIP(networkName string, subnetCIDR string, usedIPs sets.Set[string]) (string, error)` & `ReleaseFallbackIP(networkName string, ip string)`: Bounded (`/16`–`/32`), node-seeded best-effort global-unicast IPv4 `/32` allocator from `SimpleL3Network.spec.subnet` used when a `ResourceClaim` omits explicit `opaque.parameters.ips`.
- **External APIs Implemented:** None (internal persistence and state-coordination module).

#### 4. `pkg/datapath`

Isolates all Linux networking syscalls behind a `Manager` interface so `driver` and `peerrouter` can be unit-tested with fakes without privileged netlink access.

- **Public Types:**
  - `AttachRequest`: `{PodNetNS, HostInterfaceName, HostVethName, PodInterfaceName, PodIP, Subnet, MTU}`.
  - `AttachResult`: `{InterfaceName, HardwareAddress, IPs []string, HostVethName}`.
- **Public Methods (`Manager` interface & Linux netlink implementation):**
  - `NewLinuxManager() Manager`: Creates the production netlink/sysctl/iptables implementation.
  - `EnsureHostUnderlay(hostIfName string, subnetCIDR string) error`: Configures the node's secondary interface (`eth-a`) once per network—enables `net.ipv4.ip_forward=1`, sets `net.ipv4.conf.all.rp_filter=0` and `net.ipv4.conf.<hostIfName>.rp_filter=0`, detects the active `iptables` backend (`iptables-nft` vs `iptables-legacy`, preferring whichever hosts `KIND-MASQ-AGENT`), and ensures an idempotent `nat POSTROUTING` `RETURN` rule exempting `subnetCIDR` from `kindnet`'s `KIND-MASQ-AGENT` `MASQUERADE`.
  - `AttachPodInterface(req AttachRequest) (AttachResult, error)`: Idempotently creates the `veth` pair (`HostVethName` ↔ `PodInterfaceName`), moves the peer into `PodNetNS`, brings both ends up, configures `PodIP` (`/32`), link-scoped `169.254.1.1/32 dev <PodInterfaceName>`, and `<Subnet> via 169.254.1.1 dev <PodInterfaceName>` inside the pod netns (never touching `eth0` or `0.0.0.0/0`), sets `proxy_arp=1`, `proxy_delay=0`, and `rp_filter=0` on `HostVethName`, adds `<PodIP>/32 dev <HostVethName> scope link` (`netlink.SCOPE_LINK`) in the root netns, and returns the actual pod interface name, MAC, and CIDRs.
  - `DetachPodInterface(hostVethName string, podIP string) error`: Idempotently deletes `hostVethName` (which removes both ends of the `veth` pair and kernel routes tied to `hostVethName`).
  - `EnsurePeerRoute(podIPCIDR string, viaNodeIP string, hostIfName string) error`: Idempotently replaces/adds `<podIPCIDR> via <viaNodeIP> dev <hostIfName> proto 100` in the host main routing table (`netlink.RouteReplace`).
  - `DeletePeerRoute(podIPCIDR string, viaNodeIP string, hostIfName string) error`: Idempotently removes the remote `/32` peer route when a remote pod claim is deallocated or deleted.
  - `ListManagedPeerRoutes() ([]PeerRoute, error)`: Lists currently installed kernel routes tagged with custom route protocol `100` so `PeerRouter` can garbage-collect stale routes left behind across DaemonSet restarts.
- **External APIs Implemented:** None (abstracts Linux netlink, netns, sysctl, and iptables/nftables).

#### 5. `pkg/peerrouter`

Maintains cross-node L3 reachability across worker nodes without an external routing daemon or IPAM controller.

- **Public Methods:**
  - `New(nodeName string, sliceInformer resourceInformers.ResourceSliceInformer, claimInformer resourceInformers.ResourceClaimInformer, inv *inventory.DB, localStore *store.PodConfigStore, dp datapath.Manager) *PeerRouter`: Wires `ResourceSlice` and `ResourceClaim` informers with a workqueue.
  - `Run(ctx context.Context) error`: Starts informer event handlers and a reconciliation worker loop.
  - `Reconcile(ctx context.Context) error`: Computes the desired set of remote `/32` routes from active cluster `ResourceClaims` (`Status.Allocation != nil && len(Status.ReservedFor) > 0`) whose `status.devices[]` has `driver == "simplel3network.example.com"` and `pool != nodeName`, resolves each remote node's underlay IP by `(remotePool, deviceName)` from `ResourceSlices`, filters to networks locally bound in `inventory.DB` (using that local binding's `HostInterfaceName`), normalizes remote IPs to `/32`, skips any IP owned locally (`localStore.HasLocalPodIP`), diffs against `dp.ListManagedPeerRoutes()` (tagged `proto 100`), and invokes `dp.EnsurePeerRoute` / `dp.DeletePeerRoute`.
- **External APIs Implemented:**
  - `k8s.io/client-go/tools/cache.ResourceEventHandler` on `ResourceSlice` and `ResourceClaim` informers.

#### 6. `pkg/driver` (`NetworkDriver`)

The central node agent combining Kubelet's DRA plugin interface and containerd's NRI plugin interface in one process.

- **Public Lifecycle Methods:**
  - `Start(ctx context.Context, cfg Config) (*NetworkDriver, error)`: Initializes `kubeletplugin.Start` (waiting until `RegistrationStatus().PluginRegistered == true`), starts the `PublishResources` loop reading from `inventory.DB.Devices()`, starts `peerrouter.Run`, and registers the containerd NRI stub (`stub.WithPluginName(DriverName)`, `stub.WithPluginIdx("00")`, `stub.WithFailurePolicy(&api.FailurePolicy{FailRequest: true, KeepConnected: true})`).
  - `Stop()`: Gracefully stops the NRI stub, DRA kubelet helper, and closes `PodConfigStore`.
  - `PublishResources(ctx context.Context)`: Loops over `inventory.DB.Devices()` and calls `draHelper.PublishResources(ctx, resourceslice.DriverResources{...})`.
- **External API 1 — `k8s.io/dynamic-resource-allocation/kubeletplugin.DRAPlugin`:**
  - `PrepareResourceClaims(ctx context.Context, claims []*resourceapi.ResourceClaim) (map[types.UID]kubeletplugin.PrepareResult, error)`: Invoked by Kubelet (`NodePrepareResources`) prior to sandbox creation. Enforces 1:1 Pod-to-Claim ownership via `claim.Status.ReservedFor` (`APIGroup == "" && Resource == "pods"`; retryable error if empty, rejected if >1 pod), matches `Devices.Config` (supporting empty `Requests` as wildcard and claim-over-class precedence), validates that manual `/32` IPs fall within `SimpleL3Network.spec.subnet` (or allocates a fallback IP), detects/prevents duplicate `PodInterfaceName` collisions per pod (auto-assigning `net1`, `net2`, ... when omitted), ensures host underlay readiness (`dp.EnsureHostUnderlay`), persists `DeviceConfig` in `PodConfigStore`, and returns prepared `kubeletplugin.Device` entries.
  - `UnprepareResourceClaims(ctx context.Context, claims []kubeletplugin.NamespacedObject) (map[types.UID]error, error)`: Invoked by Kubelet (`NodeUnprepareResources`) after pod teardown. Reads devices via `store.GetClaimDevices(claim.UID, claim.NamespacedName)`, ensures any leftover host `veth` is removed (`dp.DetachPodInterface`) **first** (so transient detach failures remain retryable), then persists removal via `store.DeleteClaim(claim.UID, claim.NamespacedName)`, releases fallback IPs, and clears driver-owned `ResourceClaim.status.devices[]` entries (ignoring `NotFound`/deallocated claims).
  - `HandleError(ctx context.Context, err error, msg string)`: Logs via `apimachinery/pkg/util/runtime.HandleErrorWithContext`, and cancels the driver's main context when `!errors.Is(err, kubeletplugin.ErrRecoverable)` so Kubernetes restarts a driver stuck on fatal slice errors.
  - `WatchHealthStatus(ctx context.Context, healthCh chan<- kubeletplugin.DeviceHealthReport) error`: Required by the Kubernetes 1.37 `DRAPlugin` contract; returns `kubeletplugin.ErrHealthNotSupported` (matching `kubeletplugin.HealthService(false)`).
- **External API 2 — `github.com/containerd/nri/pkg/stub` Plugin Handlers:**
  - `Synchronize(ctx context.Context, pods []*api.PodSandbox, containers []*api.Container) ([]*api.ContainerUpdate, error)`: Reconciles runtime sandbox netns paths into `PodConfigStore` on driver startup/reconnect.
  - `RunPodSandbox(ctx context.Context, pod *api.PodSandbox) error`: Runs immediately after `kindnet` CNI sets up `eth0`. Looks up `PodConfig` by `pod.GetUid()`, rejects host-network pods that claim secondary devices, calls `dp.AttachPodInterface` for each prepared device, records the pod netns, and triggers asynchronous `ResourceClaim` status reporting.
  - `StopPodSandbox(ctx context.Context, pod *api.PodSandbox) error`: Calls `dp.DetachPodInterface` for each attached device of the stopping pod (non-fatal on already-removed links so pod shutdown is never blocked).
  - `RemovePodSandbox(ctx context.Context, pod *api.PodSandbox) error`: Performs any remaining in-memory pod sandbox cleanup.
  - `Shutdown(ctx context.Context)`: Logs containerd runtime shutdown.

#### 7. `pkg/controller` (`SimpleL3NetworkController`)

A lightweight single-replica cluster controller responsible exclusively for `SimpleL3Network.status`.

- **Public Methods:**
  - `New(sl3Client sl3Clientset.Interface, sl3Informer sl3Informers.SimpleL3NetworkInformer, pnkInformer mnInformers.PodNetworkKindInformer, sliceInformer resourceInformers.ResourceSliceInformer) *Controller`: Registers informers and workqueue triggers.
  - `Run(ctx context.Context, workers int) error`: Waits for informer cache sync and processes `SimpleL3Network` keys until shutdown.
  - `Reconcile(ctx context.Context, name string) error`: Evaluates whether a compliant `PodNetworkKind` exists for `SimpleL3Network` and whether at least one `ResourceSlice` with `spec.driver == "simplel3network.example.com"` advertises both `multinetwork.networking.x-k8s.io/podNetworkKind == compliantPNK.Name` and `multinetwork.networking.x-k8s.io/podNetwork == name`, then updates `SimpleL3Network.status.conditions[type="Ready"]`.
- **External APIs Implemented:**
  - `k8s.io/client-go/tools/cache.ResourceEventHandler` on `SimpleL3Network`, `PodNetworkKind`, and `ResourceSlice` informers.

### Execution of Required Actions & Status Management

The table below maps every required cluster/node action to the exact module, trigger, and Kubernetes/OS mechanism used in the implementation:

| Required Action | Owner Module | Trigger | Concrete Implementation Mechanism |
| :--- | :--- | :--- | :--- |
| Write `PodNetworkKind.status` (`ImplementationTypeReady`) | Upstream `multi-network-controller` | `PodNetworkKind` or CRD changes | Handled entirely upstream (currently checks CRD/discovery existence and `TypeConflict`; optional supplemental RBAC grants `get`/`list`/`watch` on `simplel3networks` for future finalizer support). |
| Write `SimpleL3Network.status.conditions` (`Ready`) | `pkg/controller` | `SimpleL3Network`, `PodNetworkKind`, or `ResourceSlice` change | `meta.SetStatusCondition` + `sl3Client.SimpleL3Networks().UpdateStatus(...)` (only updates when condition status/reason/observedGeneration changes). |
| Publish & refresh `ResourceSlice` | `pkg/inventory` → `pkg/driver` | Netlink link/addr change, `SimpleL3Network` or `PodNetworkKind` update | `inventory.DB` builds `[]resourceapi.Device` (`allowMultipleAllocations: true`, `podNetworkKind`, `podNetwork`, `interfaceName`, `nodeIPv4`; omitting `podNetworkNamespace`); `driver.PublishResources` calls `draHelper.PublishResources`. |
| Parse manual IP config / fallback IP allocation | `pkg/driver` + `pkg/store` | Kubelet `NodePrepareResources` (`PrepareResourceClaims`) | Matches `claim.Status.Allocation.Devices.Config` (`Opaque.Driver == DriverName`), calls `ParseAndValidateClaimParameters`, or allocates a free IP from `SimpleL3Network.spec.subnet` if omitted; persists `DeviceConfig` in `PodConfigStore`. |
| Attach secondary `net1` `veth` & pod/host routes | `pkg/driver` → `pkg/datapath` | Containerd NRI `RunPodSandbox` (after `kindnet` configures `eth0`) | Reads cached `PodConfig` (zero API calls in critical path), creates `veth`, configures `net1` `/32` IP + `169.254.1.1/32` link route + subnet route without altering `eth0`/`0.0.0.0/0`, configures host `proxy_arp`/`proxy_delay=0`/`rp_filter`/local `scope link` `/32` route and `POSTROUTING RETURN` exemption. |
| Write `ResourceClaim.status.devices[]` (`data.podNetwork` + `networkData`) | `pkg/driver` | Immediately after `dp.AttachPodInterface` succeeds in `RunPodSandbox` | Asynchronous `Get` + keyed `(Driver, Pool, Device, ShareID)` in-place merge + `UpdateStatus` (batched per claim, with UID and `ResourceVersion` optimistic-concurrency checks) writing `v1alpha1.DeviceStatus` JSON into `Data`, `NetworkDeviceData` into `NetworkData`, and `Ready`/`NetworkReady` into `Conditions`. |
| Sync cross-node `/32` peer routes | `pkg/peerrouter` → `pkg/datapath` | Remote `ResourceClaim` status update or `ResourceSlice` change | Maps remote `(pool, device)` → `nodeIPv4` from `ResourceSlice`, skips local pod IPs, calls `dp.EnsurePeerRoute` / `dp.DeletePeerRoute` via local `eth-a` (`proto 100`). |
| Teardown interface, host routes & claim state | `pkg/driver` → `pkg/datapath` + `pkg/store` | NRI `StopPodSandbox` & Kubelet `UnprepareResourceClaims` | Reads `GetClaimDevices`, deletes host `veth` link first (kernel auto-cleans pod peer and `dev sl3*` routes), then persists `DeleteClaim` by `ClaimUID`, releases fallback IP, and clears driver status devices. |

#### Detailed Mechanics of Key Actions

1. **Writing `ResourceClaim.status.devices[]` (Non-Blocking Batched `Get` + `UpdateStatus` Pattern):**
   - Containerd enforces a tight timeout (default ~2s–5s) on NRI `RunPodSandbox` hooks, so performing a synchronous API write inside `RunPodSandbox` risks pod startup failures under API server load.
   - Instead, once `dp.AttachPodInterface` succeeds for all prepared devices of the pod, `RunPodSandbox` groups attached devices by `DeviceConfig.Claim` and constructs deterministic `[]resourceapi.AllocatedDeviceStatus` entries per `ResourceClaim`:
     - Copies `Driver`, `Pool`, `Device`, and `ShareID` verbatim from `DeviceConfig` (originally captured from `claim.Status.Allocation.Devices.Results[]`) so Kubernetes status validation accepts each entry.
     - Marshals `mnv1alpha1.DeviceStatus{PodNetwork: &mnv1alpha1.PodNetwork{Kind: cfg.PodNetworkKindName, Name: cfg.PodNetworkName}}` (leaving `Namespace: nil` for cluster-scoped `SimpleL3Network`) into `runtime.RawExtension` and attaches it to `Data`.
     - Populates `NetworkData` (`InterfaceName`, `HardwareAddress`, and `IPs`).
     - Sets `Ready` (`Reason: "NetworkDeviceReady"`) and `NetworkReady` (`Reason: "NetworkReady"`) conditions to `True`.
   - Each claim update runs asynchronously using `Get` → UID & allocation check → keyed `(Driver, Pool, Device, ShareID)` in-place merge into `claim.Status.Devices` → `kubeClient.ResourceV1().ResourceClaims(ns).UpdateStatus(...)` with bounded exponential backoff retries (retrying `409 Conflict` and transient errors, aborting if the claim is unprepared or recreated with a new UID, and emitting a Kubernetes Warning `Event` on exhausted retries).
   - **Why `Get` + `UpdateStatus` instead of Server-Side Apply (`ApplyStatus`):** Merging only entries keyed by `(Driver, Pool, Device, ShareID)` preserves entries owned by other DRA drivers (such as GPU/RDMA drivers) sharing the same `ResourceClaim` while leaving `status.allocation` byte-for-byte untouched. On Kubernetes 1.35 (upstream `kubernetes/kubernetes#143901`), `ApplyStatus` re-serializes `runtime.RawExtension` fields inside `status.allocation.devices.config[].opaque.parameters` with alphabetically sorted JSON keys, tripping `kube-apiserver`'s byte-for-byte immutability check (`status.allocation: field is immutable`) whenever a claim's opaque parameters were originally created with non-canonical key order.

2. **Deterministic Host `veth` Naming & Idempotency:**
   - Because containerd may retry `RunPodSandbox` or Kubelet may retry `NodePrepareResources`, both hooks are strictly idempotent:
     - `HostVethName` is derived deterministically from `podUID` and `store.DeviceKey(deviceName, shareID)` (e.g., `fmt.Sprintf("sl3%x", sha256.Sum256([]byte(string(podUID) + "/" + key))[:6])` — `"sl3"` + 12 hex chars = 15 chars, fitting Linux's `IFNAMSIZ` limit and avoiding collisions across shares of the same device).
     - `PrepareResourceClaims` checks `store.GetPodConfig(podUID)` first and reuses an already-prepared `DeviceConfig` rather than allocating a second fallback IP.
     - `AttachPodInterface` checks whether `PodInterfaceName` already exists inside `PodNetNS` with the expected IP before creating a new `veth` pair; if an orphaned host `HostVethName` exists from an interrupted attempt, it deletes and recreates it cleanly.

3. **Required Cluster RBAC (Including Optional `multi-network-controller` Access):**
   - **`simplel3network-driver` ServiceAccount:** `get` on `nodes` (`""`, used by `resourceslice.StartController` to resolve Node UID for `ownerReferences`); `get`/`list`/`watch` on `podnetworkkinds` (`multinetwork.networking.x-k8s.io`), `simplel3networks` (`simplel3network.example.com`), `resourceslices` (`resource.k8s.io`), and `resourceclaims` (`resource.k8s.io`); `create`/`update`/`patch`/`delete` on `resourceslices`; `patch`/`update` on `resourceclaims/status`; `associated-node:patch`/`associated-node:update` on `resourceclaims/driver` scoped to `resourceNames: ["simplel3network.example.com"]` (required when `DRAResourceClaimGranularStatusAuthorization` is enabled—Beta and on by default in Kubernetes 1.36+—and backwards-compatible with Kubernetes 1.35; out-of-cluster runs without a node-bound ServiceAccount token would require `arbitrary-node:*`); and `create`/`patch` on `events`.
   - **`simplel3network-controller` ServiceAccount:** `get`/`list`/`watch` on `podnetworkkinds`, `simplel3networks`, and `resourceslices`; `update`/`patch` on `simplel3networks/status`.
   - **Optional forward-looking RBAC for `multi-network-controller-service-account`:** Not required for `ImplementationTypeReady=True` in the current `multi-network-controller`, but included in `deploy/rbac/multi-network-controller-rbac.yaml` to grant `get`, `list`, and `watch` on `simplel3networks` once upstream implements deletion-protection finalizer checks.

## Appendix: IP Allocation and Management (Node IPAM)

The PoC design above assigns secondary pod IPs manually via `ResourceClaim` opaque parameters (with optional subnet fallback). Below we outline how this design extends to automated cluster-wide IPAM using the standalone [Node IPAM Controller](https://github.com/kubernetes-sigs/node-ipam-controller).

To associate a `ClusterCIDR` with a `PodNetworkKind`-managed secondary network (using `192.168.0.0/16` so it remains disjoint from `kindnet`'s `10.244.0.0/16` primary pod subnet), we annotate `ClusterCIDR` with `podNetworkKind` and `podNetwork`:

```yaml
apiVersion: networking.x-k8s.io/v1
kind: ClusterCIDR
metadata:
  name: blue-network-cidrs
  annotations:
    multinetwork.networking.x-k8s.io/podNetworkKind: "simplel3network"
    multinetwork.networking.x-k8s.io/podNetwork: "blue-network"
spec:
  perNodeHostBits: 8
  ipv4: 192.168.0.0/16
```

Four architectural changes enable multi-network support in the Node IPAM Controller:

1. **Per-Network CIDR Pools:** Identify `ClusterCIDR` annotations `multinetwork.networking.x-k8s.io/podNetworkKind` (resolving to `default` if omitted when `podNetwork` is present) and `multinetwork.networking.x-k8s.io/podNetwork`. Unannotated `ClusterCIDR` resources continue managing the default network. Maintain independent CIDR allocators per `(podNetworkKind, podNetwork, podNetworkNamespace)` tuple.
2. **`ResourceSlice`-Driven Node Discovery:** Watch `resource.k8s.io/v1` `ResourceSlice` objects and identify `spec.nodeName` nodes advertising devices with matching `podNetworkKind` and `podNetwork` attributes, allocating per-node pod CIDRs only to connected nodes.
3. **Exporting Node Pod CIDRs:** Record allocated pod CIDRs into the annotations of each eligible node's `ResourceSlice` (e.g., `networking.kubernetes.io/podCIDRs: '["192.168.1.0/24"]'`).
4. **Cluster-Wide Node-to-PodCIDR Map:** Record the node-to-podCIDRs map in `ClusterCIDR.metadata.annotations["multinetwork.networking.x-k8s.io/pod-cidrs"]` (key: node name; value: pod CIDR list) so node drivers can program subnet-level peer routes over `eth-a`.

### Resource Management Changes with Node IPAM

When using Node IPAM, each `Device` in `ResourceSlice` exposes consumable IP capacity via `capacity.ips` (`DRAConsumableCapacity`), initialized to `"0"` until Node IPAM assigns pod CIDRs to the node:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceSlice
metadata:
  name: kind-worker1-simplel3network
spec:
  driver: simplel3network.example.com
  nodeName: kind-worker1
  pool:
    name: kind-worker1
    generation: 1
    resourceSliceCount: 1
  devices:
  - name: blue-network
    allowMultipleAllocations: true
    attributes:
      multinetwork.networking.x-k8s.io/podNetworkKind:
        string: simplel3network
      multinetwork.networking.x-k8s.io/podNetwork:
        string: blue-network
      simplel3network.example.com/interfaceName:
        string: eth-a
      simplel3network.example.com/nodeIPv4:
        string: 10.1.1.4
    capacity:
      # Number of allocatable secondary pod IPs on this node for blue-network.
      # Initialized to 0; updated to match allocated podCIDRs size.
      ips:
        value: "0"
        requestPolicy:
          default: "1"
```

Workloads do not manually specify pod IPs in `config.opaque`; instead, they request IP capacity via `exactly.capacity.requests`:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: blue-network-claim
  namespace: default
spec:
  devices:
    requests:
    - name: network-request
      exactly:
        deviceClassName: simple-l3-net-deviceclass
        selectors:
        - cel:
            expression: device.attributes["multinetwork.networking.x-k8s.io"].podNetwork == "blue-network"
        capacity:
          requests:
            ips: "1"
```

The `SimpleL3Network` node plugin carries out three additional tasks:

1. Initialize `capacity.ips.value` to `"0"` when creating the node's `ResourceSlice`, preventing pods claiming `blue-network` from scheduling onto the node before pod CIDRs are assigned.
2. Watch `ResourceSlice` annotations on the local node; when `networking.kubernetes.io/podCIDRs` is populated, update `capacity.ips.value` to the usable IP count and allocate individual pod IPs from that CIDR during `NodePrepareResources`.
3. Watch `ClusterCIDR` `multinetwork.networking.x-k8s.io/pod-cidrs` (paired with peer `nodeIPv4` attributes on `ResourceSlices`) to program cross-node subnet routes over `eth-a` and install the `nat POSTROUTING` masquerade exemption for the cluster-wide `192.168.0.0/16` secondary CIDR.

### Pod Network Programming Changes with Node IPAM

Cross-node routing is simplified under Node IPAM because pods on each node receive IPs from a contiguous per-node pod CIDR block, requiring only one subnet route per remote node on `eth-a` rather than per-pod `/32` routes.

For example, if `node-a` (`10.1.1.4` on `eth-a`) runs `pod-a1` (`192.168.1.9` on `inf-a1`) and `pod-a2` (`192.168.1.10` on `inf-a2`) from `192.168.1.0/24`, and `node-b` (`10.1.1.5` on `eth-a`) is allocated `192.168.2.0/24`, `node-a` programs:

```bash
192.168.2.0/24 via 10.1.1.5 dev eth-a
192.168.1.9/32 dev sl3a1b2c3d4e5f6 scope link
192.168.1.10/32 dev sl3b2c3d4e5f601 scope link
```

Inside `pod-a1`, the secondary subnet route covers the full `ClusterCIDR` (`192.168.0.0/16 via 169.254.1.1 dev net1`), while `default via 10.244.1.1 dev eth0` remains untouched. *(If a host virtual bridge `brdg0` were used instead, the local `/32` routes would be replaced by `192.168.1.0/24 dev brdg0 proto kernel scope link`.)*

IPv4 forwarding and loose/disabled `rp_filter` are enabled as before:

```bash
sysctl -w net.ipv4.ip_forward=1
```

### Operation Sequences with Node IPAM

1. **(Cluster Admin)** Deploys Kind with `kindnet` (`eth0`) and secondary bridge (`eth-a`), and installs `PodNetworkKind` (`simplel3network`), `DeviceClass` (`simple-l3-net-deviceclass`), `SimpleL3Network` CRD, `multi-network-controller`, Node IPAM Controller, and `simplel3network-driver`.
2. **(User / Admin)** Creates `SimpleL3Network` (`blue-network` on `eth-a`) and `ClusterCIDR` (`blue-network-cidrs` annotated with `podNetworkKind: simplel3network` and `podNetwork: blue-network`, `ipv4: 192.168.0.0/16`, `perNodeHostBits: 8`).
3. **(Node IPAM Controller)** Initializes CIDR allocation state for `(simplel3network, blue-network)`. No pod CIDRs are allocated yet.
4. **(`SimpleL3Network` DraNet Driver)** Discovers `eth-a` on `kind-worker1` and publishes `ResourceSlice` (`kind-worker1-simplel3network`) with `capacity.ips.value: "0"`.
5. **(Node IPAM Controller)** Observes `kind-worker1-simplel3network`, allocates `192.168.1.0/24` to `kind-worker1`, and writes `networking.kubernetes.io/podCIDRs: '["192.168.1.0/24"]'` to the `ResourceSlice` annotations (and updates `ClusterCIDR` `pod-cidrs`).
6. **(`SimpleL3Network` DraNet Driver)** Observes the pod CIDR annotation, updates `capacity.ips.value` in `ResourceSlice` (e.g., `"254"`), and programs peer subnet routes (`192.168.x.0/24 via <peer-node-ip> dev eth-a`) for all peer nodes connected to `blue-network`.
7. **(User)** Creates `ResourceClaim` (`blue-network-claim` requesting `capacity.requests.ips: "1"`) and `Pod` (`work-pod`).
8. **(Kubernetes Scheduler)** Matches `DeviceClass`, CEL selector, and `ips` capacity on `kind-worker1`, allocates the device with `consumedCapacity.ips: "1"`, and schedules `work-pod`.
9. **(Kubelet + `kindnet` + DraNet Driver)** `NodePrepareResources` allocates `192.168.1.10/32` from `192.168.1.0/24`, `kindnet` configures primary `eth0`, NRI `RunPodSandbox` attaches `net1` ↔ `inf-a1` and programs routes, and `simplel3network-driver` updates `ResourceClaim.status.devices[]`:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: blue-network-claim
  namespace: default
spec:
  devices:
    requests:
    - name: network-request
      exactly:
        deviceClassName: simple-l3-net-deviceclass
        selectors:
        - cel:
            expression: device.attributes["multinetwork.networking.x-k8s.io"].podNetwork == "blue-network"
        capacity:
          requests:
            ips: "1"
status:
  allocation:
    devices:
      results:
      - request: network-request
        driver: simplel3network.example.com
        pool: kind-worker1
        device: blue-network
        shareID: 8e7acdf9-0290-4ecd-a801-a654b021d2b7
        consumedCapacity:
          ips: "1"
  devices:
  - driver: simplel3network.example.com
    pool: kind-worker1
    device: blue-network
    shareID: 8e7acdf9-0290-4ecd-a801-a654b021d2b7
    data:
      podNetwork:
        kind: simplel3network
        name: blue-network
    networkData:
      interfaceName: net1
      ips:
      - 192.168.1.10/32
      hardwareAddress: 5a:9f:d8:84:fb:51
```
