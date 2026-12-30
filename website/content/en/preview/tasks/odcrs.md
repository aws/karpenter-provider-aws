---
title: "Utilizing On-Demand Capacity Reservations and Capacity Blocks"
linkTitle: "Utilizing ODCRs and Capacity Blocks"
---

<i class="fa-solid fa-circle-info"></i> <b>Feature State: </b> [Beta]({{<ref "../reference/settings#feature-gates" >}})

Karpenter introduced native support for [EC2 On-Demand Capacity Reservations](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-capacity-reservations.html)  (ODCRs) in [v1.3](https://github.com/aws/karpenter-provider-aws/releases/tag/v1.3.0), enabling users to select upon and prioritize specific capacity reservations.
In [v1.6](https://github.com/aws/karpenter-provider-aws/releases/tag/v1.6.0), this support was expanded to include [EC2 Capacity Blocks for ML](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-capacity-blocks.html). In [v1.10](https://github.com/aws/karpenter-provider-aws/releases/tag/v1.10.0), this was further extended to support [Interruptible Capacity Reservations](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/interruptible-capacity-reservations.html).
To enable native ODCR support, ensure the [`ReservedCapacity` feature gate]({{< relref "../reference/settings#feature-gates" >}}) is enabled.

{{% alert title="Note" color="primary" %}}
If you were previously utilizing `open` ODCRs using Karpenter, review the [migration section]({{< relref "#migrating-from-previous-versions" >}}) of this task before enabling this feature.
{{% /alert %}}

## Selecting Capacity Reservations

To configure native ODCR support, you will need to make updates to both your EC2NodeClass and NodePool.
First, you should configure `capacityReservationSelectorTerms` on your EC2NodeClass.
Similar to `amiSelectorTerms`, you can specify a number of terms which are ANDed together to select ODCRs in your AWS account.
The following example demonstrates how to select all capacity reservations tagged with `application: foobar` in addition to `cr-56fac701cc1951b03`:

```yaml
capacityReservationSelectorTerms:
- tags:
    application: foobar
- id: cr-56fac701cc1951b03
```

{{% alert title="Note" color="primary" %}}
Capacity blocks are modeled as on-demand capacity reservations in EC2.
To select capacity blocks, specify them in your `capacityReservationSelectorTerms` in the same way you would for a default ODCR.
{{% /alert %}}

For more information on configuring `capacityReservationSelectorTerms`, see the [NodeClass docs]({{< relref "../concepts/nodeclasses#speccapacityreservationselectorterms" >}}).

Additionally, you will need to update your NodePool to be compatible with ODCRs.
Karpenter doesn't model ODCRs as standard on-demand capacity, and instead uses a dedicated capacity type: `reserved`.
For a NodePool to utilize ODCRs, it must be compatible with `karpenter.sh/capacity-type: reserved`.
The following example demonstrates how to configure a NodePool to prioritize ODCRs and fallback to on-demand capacity:

```yaml
requirements:
- key: karpenter.sh/capacity-type
  operator: In
  values: ['reserved', 'on-demand']
```

Additionaly, Karpenter supports the following scheduling labels:

| Label                                                  | Example                       | Description                                       |
| ------------------------------------------------------ | ----------------------------- | ------------------------------------------------- |
| `karpenter.k8s.aws/capacity-reservation-id`            | `cr-56fac701cc1951b03`        | The capacity reservation's ID                     |
| `karpenter.k8s.aws/capacity-reservation-type`          | `default` or `capacity-block` | The type of capacity reservation                  |
| `karpenter.k8s.aws/capacity-reservation-interruptible` | `true` or `false`             | Whether the capacity reservation is interruptible |

These labels will only be present on reserved nodes.
They are supported as NodePool requirements and as pod scheduling constaints (e.g. [node affinity](https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/#node-affinity)).

{{% alert title="Warning" color="warning" %}}
Karpenter does **not** support open matching for ODCRs.
This means that all ODCRs you wish to utilize, even those with `open` instance eligibility, must be included in your NodeClass' `spec.capacityReservationSelectorTerms`.
{{% /alert %}}

## Prioritization Behavior

NodePools are not limited to a single compatible capacity-type -- they can be compatible with any combination of the available capacity-types (`on-demand`, `spot`, and `reserved`).
Consider the following NodePool requirements:

```yaml
requirements:
- key: karpenter.sh/capacity-type
  operator: In
  values: ['reserved', 'on-demand', 'spot']
```

In this example, the NodePool is compatible with all capacity types.
Karpenter will prioritize ODCRs, but if none are available or none are compatible with the pending workloads it will fallback to spot or on-demand.
Similarly, Karpenter will prioritize reserved capacity during consolidation.
Since ODCRs are pre-paid, Karpenter will model them as free and consolidate spot / on-demand nodes when possible.

## Disrupting Nodes in Full Reservations

For [Drift]({{<ref "../concepts/disruption#drift" >}}) and [Node Auto Repair]({{<ref "../concepts/disruption#node-auto-repair" >}}), Karpenter pre-spins a replacement before it terminates a node.
When a node's reservation is full and its pods can't run anywhere else, such as on on-demand or spot capacity in the same NodePool or in a lower-weight NodePool, Karpenter can't pre-spin a replacement, and Drift and Node Auto Repair are blocked for that node.
To replace these nodes within the same reservation, enable the `TerminateFirstDrift` and `TerminateFirstRepair` [feature gates]({{<ref "../reference/settings#feature-gates" >}}). `TerminateFirstRepair` has no effect unless `NodeRepair` is enabled, and has no effect with `--legacy-node-repair`.
Karpenter will then terminate the node first and launch its replacement into the freed reservation slot.
The gates apply to every NodePool in the cluster, including static NodePools, which also terminate nodes first when they reach their `limits.nodes`.
See [Terminate-First Disruption]({{<ref "../concepts/disruption#terminate-first-disruption" >}}) for details.

{{% alert title="Warning" color="warning" %}}
Terminate-first disruption can leave the node's pods pending for a long time. Read the Warning in [Terminate-First Disruption]({{<ref "../concepts/disruption#terminate-first-disruption" >}}) before you enable it.
{{% /alert %}}

## Expiration

An instance launched into an ODCR is not necessarily in that ODCR indefinitely.
The ODCR could expire, be cancelled, or the instance could be manually removed from the ODCR.
If any of these occur, and Karpenter detects that the instance no longer belongs to an ODCR, it will update the `karpenter.sh/capacity-type` label to `on-demand`.

Without the `ReservedCapacityMigration` [AWS feature gate]({{<ref "../reference/settings#aws-specific-feature-gates" >}}), the node keeps its `karpenter.k8s.aws/capacity-reservation-interruptible` label. No on-demand offering allows that label, so once the NodeClaim is more than an hour old, Karpenter marks it drifted (`InstanceTypeNotFound`) and replaces it.
With `ReservedCapacityMigration`, Karpenter also removes that label, and the node keeps running as on-demand. See [Behavior changes](#behavior-changes).

### Capacity Blocks

Unlike default ODCRs, Capacity Blocks must have an end time.
Additionally, instances launched into a capacity block will be terminated by EC2 ahead of the end time, rather than becoming standard on-demand capacity.

From the [AWS docs](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-capacity-blocks.html):

> You can use all the instances you reserved until 30 minutes (for instance types) or 60 minutes (for UltraServer type) before the end time of the Capacity Block.
> With 30 minutes (for instance types) or 60 minutes (for UltraServer types) left in your Capacity Block reservation, we begin terminating any instances that are running in the Capacity Block.
> We use this time to clean up your instances before delivering the Capacity Block to the next customer.

Karpenter will preemptively begin draining nodes launched for capacity blocks 10 minutes before EC2 begins termination, ensuring your workloads can gracefully terminate before reclaimation.

### Interruptible Capacity Reservations

Unlike default ODCRs, capacity launched from interruptible ODCRs can be interrupted when capacity is reclaimed back the source ODCR.

From the [AWS docs](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/interruptible-capacity-reservations.html), when capacity is reclaimed:

> Running instances receive a 2-minute interruption warning through EventBridge events.
> After the notice period, running instances in the reclaimed capacity enter a shutting down state and get terminated.

Karpenter will begin draining nodes launched for IODCRs when the 2-minute interruption warning is recieved.

## Migrating Running Nodes into Capacity Reservations

<i class="fa-solid fa-circle-info"></i> <b>Feature State: </b> [Alpha]({{<ref "../reference/settings#aws-specific-feature-gates" >}})

With the `ReservedCapacityMigration` [AWS feature gate]({{<ref "../reference/settings#aws-specific-feature-gates" >}}) enabled, Karpenter moves running on-demand nodes into a capacity reservation the EC2NodeClass selects, without replacing them. No pods or nodes restart.
It uses [ModifyInstanceCapacityReservationAttributes](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyInstanceCapacityReservationAttributes.html), which needs the `ec2:ModifyInstanceCapacityReservationAttributes` permission on the controller role.
The gate has no effect without the `ReservedCapacity` feature gate.

### Behavior changes

{{% alert title="Warning" color="warning" %}}
Enabling `ReservedCapacityMigration` changes how Karpenter treats nodes that already exist:

- **Running on-demand nodes become reserved.** A node that fits a selected reservation is re-targeted at it and relabeled `karpenter.sh/capacity-type: reserved` with the reservation's labels. Pods on it keep running. A pod that requires `on-demand`, or a DaemonSet that would start running on the node once it's `reserved`, stops the move, but one that shows up while the node moves doesn't stop the relabel. Anything else that selects nodes by these labels, such as load balancer target node labels, sees the change.
- **Selected reservations fill with running nodes.** Their free slots are no longer kept for scale-up.
- **Nodes whose reservation ended move again.** A node whose reservation is cancelled or expires is relabeled `on-demand`, then moved into another selected reservation that fits, so its labels go `reserved`, `on-demand`, `reserved`.
- **Demoted nodes are no longer replaced by drift.** Karpenter removes `karpenter.k8s.aws/capacity-reservation-interruptible` along with the other reservation labels when it relabels a node `on-demand`. Without the gate, that label stays and drift replaces the node once its NodeClaim is an hour old. A node relabeled `on-demand` before the gate was turned on keeps the label, so drift can still replace it. See [Expiration](#expiration).
- **Migrated nodes are reserved for consolidation and drift.** Consolidation prices them as reserved, and removing their reservation from `capacityReservationSelectorTerms` drifts them.
- **Moves can't be undone.** A moved node stays in its reservation until it's replaced or the reservation ends, and a node that queues for a full reservation can't be moved elsewhere. See [When a move queues](#when-a-move-queues).
- **New EC2 calls and permission.** Karpenter calls `ModifyInstanceCapacityReservationAttributes`, which every cluster in the account and Region shares one request limit for, plus more `DescribeInstances` and `DescribeCapacityReservations`. It needs the `ec2:ModifyInstanceCapacityReservationAttributes` permission, and emits `CapacityReservationMigrationFailed` Warnings without it.
- **A new NodeClaim annotation.** Karpenter sets `karpenter.k8s.aws/capacity-reservation-migrated` on NodeClaims it moves.
- **Turning the gate off doesn't undo moves.** Moved nodes stay in their reservations. A node that was mid-move can stay labeled `on-demand` while EC2 bills it against the reservation.
{{% /alert %}}

### Example

1. Allow `reserved` in the NodePool and select reservations in the EC2NodeClass, as in the examples above.
2. Start a workload. It lands on on-demand because no reservation fits yet.
3. Create a reservation that fits the node, tagged so the EC2NodeClass selects it.
4. Within one to two minutes, Karpenter re-targets the instance. The EC2NodeClass status has to list the reservation first, then the next migration pass moves the node. Once EC2 reports it covered, the node is labeled `reserved` and the NodeClaim gets `CapacityReservationMigrationCompleted`:

```
$ kubectl get nodes -L karpenter.sh/capacity-type,karpenter.k8s.aws/capacity-reservation-id
NAME                                      CAPACITY-TYPE   CAPACITY-RESERVATION-ID
ip-10-0-1-23.us-west-2.compute.internal   reserved        cr-0123456789abcdef0
```

5. If the reservation is cancelled or expires, the node is relabeled `on-demand` within about a minute and keeps running. If another selected reservation has a free slot that fits, Karpenter then moves the node there.

### Which nodes move

Karpenter considers on-demand nodes that don't target any capacity reservation, and nodes whose capacity reservation expired or was cancelled.
A node is moved only when its NodePool and every pod on it (by required node affinity and `nodeSelector`, and for a DaemonSet pod, its DaemonSet's pod template) accept `karpenter.sh/capacity-type: reserved` and the reservation's labels, and the reservation is a `default` one in the EC2NodeClass's `status.capacityReservations` that matches the node's instance type, zone, platform and tenancy, has a free slot, and doesn't end within an hour.
A node also isn't moved if a DaemonSet would start running on it once it's labeled `reserved`, for example one whose `nodeSelector` is `karpenter.sh/capacity-type: reserved` and that tolerates the node's taints. That pod would need room the node may not have, and could preempt your workloads. These nodes show up in `karpenter_capacity_reservation_migration_ineligible{reason="daemonset_incompatible"}`.
A pod or DaemonSet with `nodeSelector: {karpenter.sh/capacity-type: on-demand}` stops every node it runs on from moving. If it only needs to stay off spot, use a required node affinity of `karpenter.sh/capacity-type` `NotIn` `[spot]` instead, which allows `reserved`.
Karpenter picks the reservation that ends last, and one with no end date before any other. Nodes whose NodeClaim, NodePool or EC2NodeClass is being deleted aren't moved, and neither are nodes that aren't `Ready` or are cordoned.

Karpenter keeps the node labeled `on-demand` until EC2 reports it covered, so a failed or slow move doesn't change its labels. A node whose reservation is cancelled or expires is labeled `on-demand` first, so if Karpenter moves it into another reservation its labels go `reserved`, `on-demand`, `reserved` over a minute or two. It makes at most 2 Modify calls per second, so 500 nodes take about 4-5 minutes.
If the controller role lacks the permission, Karpenter changes no labels, emits a Warning `CapacityReservationMigrationFailed` on the EC2NodeClass naming the missing permission, and retries after 5 minutes.
If a Modify call fails for another reason, other than throttling, the NodeClaim gets a Warning `CapacityReservationMigrationFailed` with the reservation ID and the EC2 error code, and Karpenter retries the node after 5 minutes.

Karpenter only relabels nodes it moved itself. A node re-targeted outside Karpenter keeps the labels it has today.

### When a move queues

If the reservation fills between Karpenter's check and its Modify call, EC2 still accepts the call and queues the node for that reservation.
The node stays on-demand and stays labeled `on-demand`. EC2 doesn't let a running queued node be moved to another reservation or back to on-demand, so Karpenter leaves it alone.
EC2 covers it when a slot in that reservation frees, or when the reservation grows. If the reservation ends first, the node can move again. Consolidation can also replace it.
Karpenter re-reads the reservation's free count right before each Modify call to make this rare, and tries the next selected reservation that fits if that one is full. It's most likely when another cluster or tool launches into the same reservation.
Queued nodes show up in `karpenter_capacity_reservation_migration_ineligible{reason="waiting_for_target"}`.

A queued node costs the same as it would without migration: it's billed on-demand, and the reservation is billed whether or not it's used.
You can still pay more than you expected in these cases, though never more than without migration:

- A queued node stays on-demand while another selected reservation has free slots, since it can't be moved there.
- When a slot frees, EC2 gives it to a queued node before a new launch, so that launch runs on-demand instead.
- Shrinking a reservation can uncover a node it already covered, and that node is billed on-demand.

To cover a queued node without waiting, move an unused slot into its reservation from another reservation you own with [MoveCapacityReservationInstances](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_MoveCapacityReservationInstances.html). EC2 then covers the node, and Karpenter labels it `reserved` on its next pass.
Both reservations must be active, owned by your account, and have the same instance type, platform, zone, tenancy, placement group and end date. Moving the last slot out of a reservation cancels it.

```
aws ec2 move-capacity-reservation-instances --source-capacity-reservation-id <reservation with a free slot> \
  --destination-capacity-reservation-id <reservation the node is queued for> --instance-count 1
```

### Things to know

- Pods are checked before the move, not after it. A pod that requires `on-demand` and is scheduled onto the node while it moves doesn't stop the relabel. A DaemonSet pod like that is then deleted, and any other pod is rejected with `NodeAffinity` the next time kubelet restarts, for example on a reboot. The same goes for a DaemonSet that selects reserved nodes and is created while the node moves. If a workload must never run on reserved capacity, use a NodePool that doesn't allow `reserved`.
- Relabeling changes what selects the node by label. A Service or Ingress that picks load balancer targets by `karpenter.sh/capacity-type` or a reservation label (for example `service.beta.kubernetes.io/aws-load-balancer-target-node-labels: karpenter.sh/capacity-type=on-demand`) loses each node as it moves, and can end up with no targets. Don't select targets by these labels on nodes that can migrate.
- When a reservation is cancelled or expires, its nodes are labeled `on-demand` and pods of DaemonSets that select only reserved nodes are removed from them. This is true without migration too, but a node migration moves into another reservation goes `reserved`, `on-demand`, `reserved` and loses those pods for that minute or two.
- Free slots are first come, first served across launches, moves and other clusters. Selecting a reservation fills it with running nodes that fit; don't select one you want kept free for scale-up.
- A node that can't move, for example because a pod on it requires `on-demand` or the permission is missing, can still be replaced by consolidation with a new node in the free slot. That replacement evicts its pods like any consolidation.
- Removing a reservation from `capacityReservationSelectorTerms` drifts the nodes that migrated into it.
- A move can't be undone without replacing the node. Nodes launched with the `open` preference are never moved.
- Every cluster in an AWS account and Region shares one EC2 [request limit](https://docs.aws.amazon.com/ec2/latest/devguide/ec2-api-throttling.html) for `ModifyInstanceCapacityReservationAttributes`, by default a burst of 50 calls refilled at 5 per second. Each cluster makes at most 2 calls per second, so three or more clusters moving nodes at the same time can use it up in under a minute, for example when they all select a new reservation at once. Throttled moves are retried and finish later, but anything else in the account that calls this API is throttled too. To avoid it, select a new reservation from one cluster at a time, or [request a higher limit](https://docs.aws.amazon.com/ec2/latest/devguide/ec2-api-throttling.html#throttling-increase).
- If the gate is turned off or Karpenter rolls back while a node is moving, the node can stay labeled `on-demand` while EC2 bills it against the reservation, until migration runs again.

## Migrating From Previous Versions

Although it was not natively supported, it was possible to utilize ODCRs on previous versions of Karpenter.
If a NodeClaim's requirements happened to be compatible with an open ODCR in the target AWS account, it may have launched an instance into that open ODCR.
This could be ensured by constraining a NodePool such that it was only compatible with the desired open ODCR, and limits could be used to enable fallback to a different NodePool once the ODCR was exhausted.
This behavior is no longer supported when native on-demand capacity support is enabled.

If you were relying on this behavior, you should configure your `EC2NodeClasses` to select the desired ODCRs **before** enabling the feature gate.
You should also ensure any NodePools which you wish to use with ODCRs are compatible with `karpenter.sh/capacity-type: reserved`.
Performing these steps before enabling the feature gate will ensure that Karpenter can immediately continue utilizing your reservations, rather than falling back to on-demand.
