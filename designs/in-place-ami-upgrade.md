# In-Place AMI Upgrades for Drift

Let drift resolve an AMI change on an existing EC2 instance by replacing its root volume, instead of terminating and replacing the node.

This is the AWS provider half of [In-Place Drift Remediation](https://github.com/kubernetes-sigs/karpenter/pull/3460), which replaces `IsDrifted` with the provider-agnostic `GetDriftStatus` (`NoOp | Replace | Reboot`) and reuses the reboot lifecycle.
This document covers the EC2NodeClass opt-in and everything EC2-specific.

## Motivation

When an EC2NodeClass resolves to a new AMI, every node on the old AMI drifts and is replaced.
Terminating the instance discards its instance-store volumes and releases its capacity.
EC2 already supports the alternative: [`CreateReplaceRootVolumeTask`](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/replace-root.html) swaps the root volume for one built from a new AMI on a running instance, through a reboot, and preserves instance-store volumes.
Tracking issue: [#8735](https://github.com/aws/karpenter-provider-aws/issues/8735).

Pinterest validated the mechanism on `i4i.2xlarge`: a canary file on instance store survived `CreateReplaceRootVolumeTask` with a different AMI, and did not survive Karpenter drift.

### Use Cases

- **Instance-store stateful workloads.** Shuffle data, KV stores, search indices and model caches on local NVMe take hours to rebuild after a routine AMI rollout.
- **Capacity reservations and scarce instance types.** Replacing the instance may not get equivalent capacity back.
- **Patch compliance on long-lived nodes.** Teams that block drift on stateful pools can take AMI patches without giving up the data.

### Non-Goals

- **User data changes.** Updating user data requires a stopped instance, and [stopping discards instance-store data](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/instance-store-lifetime.html), so it cannot meet the goal. User data drift keeps replacing.
- **Drift other than AMI.** Subnet, security group, capacity reservation, placement group and static EC2NodeClass drift keep replacing.

## Proposal

### Proposed Spec

```yaml
apiVersion: karpenter.k8s.aws/v1
kind: EC2NodeClass
spec:
  amiDriftAction: ReplaceRootVolume   # ReplaceNode (default) | ReplaceRootVolume
```

- `ReplaceNode`: today's behavior.
- `ReplaceRootVolume`: prefer an in-place root volume replacement for AMI drift. Falls back to replacing the instance whenever a safety check fails or the swap fails.
  Takes effect only with the `ReplaceRootVolume` AWS feature gate enabled (alpha, disabled by default).
  With the gate disabled, the provider ignores `amiDriftAction` and AMI drift replaces instances.
  Core Karpenter gets a `RebootForDrift` package variable (default `false`) that a provider sets at startup, here from the `ReplaceRootVolume` gate.
  It is not a user-facing gate, and while it is `false` core never acts on the `Reboot` action for drift.

Each entry in `status.amis` reports whether that AMI can be swapped in place:

```yaml
status:
  amis:
    - id: ami-0abc
      requirements: [...]
      inPlaceUpgrade:
        supported: true
    - id: ami-0def
      requirements: [...]
      inPlaceUpgrade:
        supported: false
        reason: SnapshotNotReadable
    - id: ami-0ghi
      requirements: [...]
      inPlaceUpgrade:
        supported: false
        reason: Unauthorized
        message: "Controller isn't authorized to call ec2:CreateReplaceRootVolumeTask: ..."
```

An EC2NodeClass can resolve several AMIs (per architecture or variant), and each can pass or fail on its own, so the result lives on the AMI entry rather than in one EC2NodeClass condition.
A result is unknown (no `supported` value) while a check can't complete.
The sub-reconciler keeps in memory when each AMI's result became unknown, so the status carries no timestamp.
After a controller restart the 15 minute bound starts again.

An AMI cannot be swapped in place, and `reason` names the check, when:

- `ProductCodes`: the AMI carries Marketplace product codes. EC2 requires the new AMI to have the same product code and billing information as the instance, so Karpenter only swaps AMIs without product codes. Karpenter reads this from the image's `ProductCodes` in `DescribeImages`.
- `SnapshotNotReadable`: the node's account cannot create a volume from the AMI's root snapshot (`createVolumePermission`), which is common when AMIs are published from a central account. Karpenter reads this from `DescribeSnapshots` with a `snapshot-id` filter, which leaves out snapshots the account can't see. Passing `SnapshotIds` instead fails the whole call with `InvalidSnapshot.NotFound` when any one of them isn't shared, and `RestorableByUserIds=self` leaves out public snapshots.
- `Unauthorized`: the controller isn't authorized to make a call a swap to this AMI needs, and `message` names the call (see [Authorization Check](#authorization-check)).

Node-level checks run per NodeClaim and are not reported in `status.amis`, because they compare the AMI with the running instance. They cover every deterministic EC2 [requirement](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/replace-root.html), so a swap EC2 would reject never drains the node.
The AMI family and variant must be unchanged, which also keeps the architecture and virtualization type EC2 requires, and the instance must be running and not bare metal.
The Kubernetes minor version is not checked: Karpenter can't always know an AMI's Kubernetes version before it boots, for example with custom AMIs.
The user docs tell operators that an AMI update to another Kubernetes minor version is also swapped in place, so they should test that upgrade on non-production nodes first, or set `amiDriftAction: ReplaceNode` for it.
The node is also not swapped, and the event names the check, when:

- `EnaSupport`: the instance has ENA enabled and the AMI does not support it.
- `SriovNetSupport`: the instance has sriov-net enabled and the AMI does not support it.
- `TpmSupport`: the instance has NitroTPM enabled and the AMI does not.
- `BootMode`: the AMI's boot mode is `uefi` or `legacy-bios` and differs from the instance's `currentInstanceBootMode`.

These fields come from the `DescribeInstances` and `DescribeImages` responses Karpenter already fetches, so the checks add no API calls.
Encryption is not a gate: a replacement volume restored from an AMI keeps the original volume's encryption and KMS key.

AMIs with more than one volume are not rejected.
Only the root volume is replaced; volumes already attached to the instance stay attached with their data.
Bottlerocket is the main case: its AMI defines a root volume and a data volume, and the data volume keeps container images and state across the swap.

### How It Works

A swap runs in three phases: decide, swap, confirm.
This section uses "the `Reboot` action" for what `GetDriftStatus` returns and "`CloudProvider.Reboot`" for the method core calls after the drain.

1. **Decide.** `GetDriftStatus` returns `NoOp` when nothing drifted.
   It returns the `Reboot` action only when all of these hold, and `Replace` otherwise:
   - The `ReplaceRootVolume` feature gate is enabled, `amiDriftAction` is `ReplaceRootVolume` and `AMIDrift` is the only drift reason.
   - The target AMI passes the AMI-level gates, including the [authorization check](#authorization-check), in its `status.amis[].inPlaceUpgrade` entry.
     The target is the AMI the NodeClaim would launch with now.
   - The node passes the node-level checks listed under Proposed Spec, against the target AMI and the running instance.

   Every failed gate emits an event naming it.
2. **Swap.** Core commits the reboot with `DisruptionReason=Drifted`, drains the node, and calls `CloudProvider.Reboot`.
   With that reason, `CloudProvider.Reboot` runs the step 1 decision again, since the drain can end long after it.
   If the answer is now `Replace`, it returns `NodeRebootFailedError`, so core fails the reboot right away and deletes the NodeClaim, and the provisioner replaces the drained node.
   If the decision can't run, for example when an API call fails, it returns an error and core retries until the reboot's issuance timeout.
   Otherwise it starts a root volume replacement task for the target AMI instead of calling `RebootInstances`.
   If the instance already has an unfinished task, it joins that task instead of creating another.
   If the node already runs the target AMI, it does a plain reboot.
   If EC2 rejects the task, it also returns `NodeRebootFailedError`.
   Any other reboot stays `RebootInstances`.
3. **Confirm.** On every drift pass, `GetDriftStatus` reads the instance's latest root volume replacement task before the gates:
   - `pending` or `in-progress`: core's `DriftOperationInProgressError`, so the NodeClaim stays `Drifted` and core commits no disruption for it until the task ends.
     The task can still be running after core's reboot succeeds, and a `Reboot` answer then would commit a second reboot with a new `operationID`.
   - `succeeded` on the target AMI: `NoOp`, even before `status.imageID` is updated.
   - `failed` or `failed-detached`: `Replace`, and core replaces the node through its normal drift path.
   - `succeeded` on an older AMI, or no task: the gates in step 1 decide.
4. **Keep `status.imageID` current.** Core does not read the AMI back after the reboot.
   A controller watches NodeClaims that have a `Rebooting` condition.
   When the instance's task succeeds, it patches `status.imageID` to the task's AMI, which is also what `DescribeInstances` reports after the swap.
   The existing AMI drift check, and everything else that reads `status.imageID` (such as [instance type resolution](https://github.com/aws/karpenter-provider-aws/blob/e9a7e995/pkg/providers/instancetype/instancetype.go#L526)), then sees the AMI the node really runs.

Implementation details are in the [appendix](#appendix-implementation-details).

#### Authorization Check

A missing permission would otherwise make every task lookup or swap fail, so AMI drift would be silently blocked: the node is never marked `Drifted`, never rebooted and never replaced.
When the `ReplaceRootVolume` feature gate is enabled and `amiDriftAction` is `ReplaceRootVolume`, a new EC2NodeClass sub-reconciler, next to the [existing ones](https://github.com/aws/karpenter-provider-aws/blob/0851e84c1e9987d9d2ad6836a45ea382452dc9e8/pkg/controllers/nodeclass/controller.go#L109-L116), dry runs the calls a swap makes for each resolved AMI:

- `CreateReplaceRootVolumeTask` with `DryRun=true`, the task tags and the AMI, against a running instance of a NodeClaim on the EC2NodeClass.
  The instance is needed because the IAM statement is scoped by the instance's tags, and each AMI is checked because operators can narrow the image statement, for example with `ec2:Owner`.
- `DescribeReplaceRootVolumeTasks` with `DryRun=true`.
  `DescribeSnapshots` runs for real, because it is also the snapshot gate, and a denied call counts the same way.

A denied call sets the AMI's `inPlaceUpgrade` to `supported: false` with reason `Unauthorized` and a message naming the call.
When the task is denied with tags but allowed without them, the message names the missing tag-on-create permission.
AMI drift to that AMI then returns `Replace` and emits an event naming the reason, so it falls back to replacing the instance instead of stalling.
While a dry run can't complete, for example when it is throttled or keeps returning a server error, the AMI's result is unknown.
`GetDriftStatus` returns an error and retries while the result has been unknown for less than 15 minutes (tracked in memory), then returns `Replace` and emits an event, so a check that never completes delays a rollout by at most 15 minutes instead of stalling it.
With no running instance there is nothing to swap, so the AMI-level results stand until one runs.

The check only writes `status.amis`, never an EC2NodeClass condition, so it never blocks validation or launches and only decides between in-place and replace.
Dry run results are cached per AMI, like the validation controller's dry runs.
`--disable-dry-run` skips the dry runs, and the AMI-level gates still run.

### IAM

The controller policy gains one write action, its tag-on-create permission and two reads.
The write is scoped like `RebootInstances` in `AllowScopedDeletion`: the instance must carry the cluster and NodePool tags.
The task is tagged on create, so it is scoped by request tags like the resources in `AllowScopedEC2InstanceActionsWithTags`, and tagging it needs `ec2:CreateTags` with `ec2:CreateAction=CreateReplaceRootVolumeTask`, like `AllowScopedResourceCreationTagging`.
`TagSpecifications` only tags the task, so the new root volume's statement has no tag condition.
The image statement allows any AMI, matching `RunInstances` in `AllowScopedEC2InstanceAccessActions`; operators can narrow it with `ec2:Owner`.

```json
{
  "Sid": "AllowScopedReplaceRootVolume",
  "Effect": "Allow",
  "Resource": "arn:${AWS::Partition}:ec2:${AWS::Region}:*:instance/*",
  "Action": "ec2:CreateReplaceRootVolumeTask",
  "Condition": {
    "StringEquals": {
      "aws:ResourceTag/kubernetes.io/cluster/${ClusterName}": "owned"
    },
    "StringLike": {
      "aws:ResourceTag/karpenter.sh/nodepool": "*"
    }
  }
},
{
  "Sid": "AllowReplaceRootVolumeResources",
  "Effect": "Allow",
  "Resource": [
    "arn:${AWS::Partition}:ec2:${AWS::Region}::image/*",
    "arn:${AWS::Partition}:ec2:${AWS::Region}:${AWS::AccountId}:volume/*"
  ],
  "Action": "ec2:CreateReplaceRootVolumeTask"
},
{
  "Sid": "AllowScopedReplaceRootVolumeTaskWithTags",
  "Effect": "Allow",
  "Resource": "arn:${AWS::Partition}:ec2:${AWS::Region}:${AWS::AccountId}:replace-root-volume-task/*",
  "Action": "ec2:CreateReplaceRootVolumeTask",
  "Condition": {
    "StringEquals": {
      "aws:RequestTag/kubernetes.io/cluster/${ClusterName}": "owned",
      "aws:RequestTag/eks:eks-cluster-name": "${ClusterName}"
    },
    "StringLike": {
      "aws:RequestTag/karpenter.sh/nodepool": "*"
    }
  }
},
{
  "Sid": "AllowScopedReplaceRootVolumeTaskTagging",
  "Effect": "Allow",
  "Resource": "arn:${AWS::Partition}:ec2:${AWS::Region}:${AWS::AccountId}:replace-root-volume-task/*",
  "Action": "ec2:CreateTags",
  "Condition": {
    "StringEquals": {
      "aws:RequestTag/kubernetes.io/cluster/${ClusterName}": "owned",
      "aws:RequestTag/eks:eks-cluster-name": "${ClusterName}",
      "ec2:CreateAction": "CreateReplaceRootVolumeTask"
    },
    "StringLike": {
      "aws:RequestTag/karpenter.sh/nodepool": "*"
    }
  }
}
```

`ec2:DescribeReplaceRootVolumeTasks` (confirming the swap) and `ec2:DescribeSnapshots` (the snapshot gate) join `AllowRegionalReadActions`.
The [authorization check](#authorization-check) dry runs need no extra permissions: a dry run is authorized like the real call.
Whether `DeleteReplacedRootVolume=true` also needs `ec2:DeleteVolume` is not verified yet.
Encrypted root volumes need the KMS permissions EC2 requires to detach them.

### Interaction with Existing Features

- **Instance store and data volumes.** Only the root volume is replaced. Instance-store and attached data EBS volumes are untouched.
- **Capacity reservations.** The instance keeps its reservation; nothing is relaunched.
- **Repair.** Repair reboots keep calling `RebootInstances`, so they never spend the `Unhealthy` budget on drift. A repaired node that still has AMI drift swaps its root volume on a later drift pass, under the `Drifted` budget.
- **Cross-account AMIs.** The snapshot gate makes snapshot sharing a prerequisite for organizations that publish AMIs from a central account. Launch permission on the AMI is not enough.
- **AL2023 with `instanceStorePolicy: RAID0`.** On older AL2023 AMIs the instance-store RAID0 array is not reassembled after the root volume swap, so the node does not rejoin the cluster ([amazon-eks-ami#2867](https://github.com/awslabs/amazon-eks-ami/issues/2867)). [amazon-eks-ami#2869](https://github.com/awslabs/amazon-eks-ami/pull/2869) fixes it by reusing the existing array. This is not a gate. The troubleshooting docs name the first AMI release with the fix and give this user data mitigation for older AMIs:

  ```bash
  #cloud-boothook
  #!/bin/bash
  set -euo pipefail
  MD_CONFIG=/.aws/mdadm.conf
  if mdadm --detail --scan 2>/dev/null | grep -q "ARRAY" && [ ! -s "$MD_CONFIG" ]; then
    mkdir -p "$(dirname "$MD_CONFIG")"
    mdadm --detail --scan > "$MD_CONFIG"
  fi
  ```

  Without it, a node that does not rejoin never becomes `Ready`, and core deletes the NodeClaim when its observation window ends.

### Observability

- `status.amis[].inPlaceUpgrade` for AMI-level eligibility, with the failed gate as `reason`, and for missing swap permissions, `Unauthorized` with the denied call in `message`.
  An unknown result has no `supported` value, and the 15 minute fallback emits an event.
- A NodeClaim event when AMI-only drift on a `ReplaceRootVolume` EC2NodeClass falls back to replacing the instance, naming the gate that failed (for example `SnapshotNotReadable`).
- A counter of root volume replacement tasks by outcome (`succeeded`, `failed`, `failed-detached`), so operators can alert on failed swaps.
- User docs tell operators to check for leaked root volumes after failed swaps, which the task counter's `failed` outcome signals.
  The `kubernetes.io/cluster/<cluster>` and `karpenter.sh/nodepool` tags Karpenter puts on the volumes it launches are not enough to find them, because users can keep volumes on purpose with [`deleteOnTermination: false`](https://karpenter.sh/docs/concepts/nodeclasses/#specblockdevicemappings).
  The docs scope the check to `available` volumes with those tags from EC2NodeClasses whose root volume mapping does not set `deleteOnTermination: false`; such a volume outlived its instance and can be deleted once its data is no longer needed.
- Swap duration comes from core's existing reboot histograms, `karpenter_nodes_reboot_duration_seconds` and `karpenter_nodes_reboot_recovery_duration_seconds` ([metrics.go](https://github.com/kubernetes-sigs/karpenter/blob/dbc3490/pkg/controllers/nodeclaim/reboot/metrics.go#L64-L89)), which cover every reboot. [In-Place Drift Remediation](https://github.com/kubernetes-sigs/karpenter/pull/3460) adds a disruption reason label so drift swaps can be told apart from repair reboots, which gives Beta the duration data it needs.

### Edge Cases

- **AMI and subnet drift at once.** AMI is not the only drift, so the node is replaced.
- **Snapshot not shared to the node's account.** The gate fails and the node is replaced. Operators fix sharing and later rollouts go in place.
- **Controller restart mid-swap.** The NodeClaim still has its `Rebooting` condition, so the first batched lookup finds the `pending` or `in-progress` task, and `CloudProvider.Reboot` joins it instead of creating a second one.
- **AMI drifts again during a swap.** The running task finishes on the older AMI and `status.imageID` is updated to it. The next drift pass sees drift to the newer AMI and starts a new reboot with a new `operationID`.
- **Task fails and the instance boots the old AMI.** The reboot completes, the next `GetDriftStatus` sees the `failed` task and returns `Replace`, and core replaces the node through its normal drift path.
- **Task fails before the instance reboots.** If EC2 rejects the task, the reboot fails right away. Otherwise no new boot appears, and core deletes the NodeClaim when its observation window ends.
- **Task ends `failed-detached`.** The instance has no root volume and never comes back, so core deletes the NodeClaim when its observation window ends and the instance is terminated.
- **A failed task leaks the original root volume.** A task that fails shortly after it starts can go through `failing-detached` to `failed`, about 31 minutes in testing, and EC2 reattaches the original root with `DeleteOnTermination=false`.
  The node boots the old AMI and is replaced on the next drift pass, and when its instance terminates the original root stays behind as an `available` volume.
  `DeleteReplacedRootVolume` only deletes the original volume after a successful swap.
  Karpenter does not delete these volumes, so the user docs tell operators to watch for them (see [Observability](#observability)).
- **First-boot network config claims pod IPs.** The new root volume boots as a new instance, but the instance keeps its network interfaces and the secondary IPs the VPC CNI assigned to pods.
  An AMI that builds its network config from every IMDS `local-ipv4s` address of the primary interface adds those pod IPs to the host as static addresses.
  cloud-init's EC2 datasource does this by default through `apply_full_imds_network_config`.
  The host then treats the pod IPs as its own, so traffic to them never reaches the pods.
  The node still becomes `Ready` and the reboot succeeds, but pods that use pod networking crash loop, for example on timeouts to the Kubernetes API, while host network pods stay healthy.
  A launched instance has no secondary IPs at first boot, so the same AMI works on launch and fails only after a swap.
  AMIs used with `ReplaceRootVolume` must leave secondary IPs to the CNI, for example with `apply_full_imds_network_config: false`.
  This is not a gate, because Karpenter can't see how an AMI configures its network before it boots, so the user docs name it.

## Alternatives Considered

### Stop, update user data and AMI, start

Rejected because stopping an instance discards instance-store data, which is the data this feature exists to keep.

### Operator tooling outside Karpenter

Scripts that call `CreateReplaceRootVolumeTask` directly.
Rejected because they bypass disruption budgets, drains and drift state, and race Karpenter's own drift.

### Garbage collect leaked root volumes

Tag the current root with `karpenter.k8s.aws/replaced-root-volume` before creating the task, and periodically delete `available` volumes that carry that tag and the cluster tag after a grace period.
A sweeper cannot rely on the `kubernetes.io/cluster/<cluster>` and `karpenter.sh/nodepool` tags alone, because users can keep volumes on purpose with `deleteOnTermination: false`, so it needs a tag only a swap sets.
Deferred: leaks need a task to fail partway through, which is rare, and deleting volumes is a new destructive action for Karpenter.
A follow-up issue tracks it after the implementation merges.

## Backward Compatibility

- `amiDriftAction` defaults to `ReplaceNode` and is excluded from the drift hash.
  Upgrading changes nothing.
- Opting in needs the `ReplaceRootVolume` feature gate and the IAM above.
  With the gate disabled, the provider leaves core's `RebootForDrift` at `false` and `GetDriftStatus` never returns the `Reboot` action for drift, so drift behaves as it does today.
  Without it, the [authorization check](#authorization-check) marks the AMIs `Unauthorized` and AMI drift keeps replacing instances, as with `ReplaceNode`, with an event naming the reason.

## Graduation Criteria

- **Alpha:** opt-in through the `ReplaceRootVolume` AWS feature gate, documented as alpha and disabled by default, plus `amiDriftAction` per EC2NodeClass, with AWS as the first provider.
  The gate keeps the static drift controller's use of `GetDriftStatus` to clusters that opt in. Proves the gates on real fleets.
- **Beta:** after production data on swap duration across instance types, the gate is enabled by default. `amiDriftAction` keeps defaulting to `ReplaceNode`, because launching a replacement before terminating is faster, so in-place stays opt-in per EC2NodeClass for nodes whose instance-store data must survive.

## Open Questions

1. Shape of the per-AMI result: a nested `inPlaceUpgrade` object, or flat `inPlaceUpgradeSupported` and `inPlaceUpgradeReason` fields on each `status.amis` entry.
2. Root volume replacements typically take 2 to 10 minutes.
   Is core's 20 minute observation window right for them?

## Appendix: Implementation Details

- **Drift hash.** `amiDriftAction` is excluded with `hash:"ignore"`.
  [`EC2NodeClass.Hash`](https://github.com/aws/karpenter-provider-aws/blob/103b2f0a/pkg/apis/v1/ec2nodeclass.go#L553) hashes the whole spec, so without it turning the field on would drift every node on the EC2NodeClass for a non-AMI reason, and they would all be replaced.
- **Drift check order.** [`isNodeClassDrifted`](https://github.com/aws/karpenter-provider-aws/blob/103b2f0a/pkg/cloudprovider/drift.go#L45-L55) returns `AMIDrift` before it checks security groups, subnets, capacity reservations and placement groups.
  `GetDriftStatus` needs to know AMI is the only drift, so the AMI check moves after the others when `amiDriftAction` is `ReplaceRootVolume`.
- **Target AMI.** The target is the `status.amis` entry whose requirements match the NodeClaim, the same choice a launch makes.
  While its `inPlaceUpgrade` result is not computed yet, `GetDriftStatus` returns an error and the node is retried on a later pass, so turning the policy on never races into replacements.
  The AMI reconciler only carries each AMI's existing result over by AMI ID.
  The in-place upgrade sub-reconciler runs after it and writes a new AMI's result, unknown while a check can't complete and with the time it became unknown kept in memory, so the same 15 minute bound applies.
  It retries a check that couldn't complete after 1 minute and otherwise requeues every 5 minutes, so a first result normally lands well within it.
- **AMI-level gates.** Snapshot sharing and product codes can change outside Karpenter, so the in-place upgrade sub-reconciler recomputes them every 5 minutes, the same interval as the [AMI controller](https://github.com/aws/karpenter-provider-aws/blob/e9a7e995/pkg/controllers/nodeclass/ami.go#L97).
  They are not checked again before each swap: if something changed outside Karpenter, EC2 rejects the task and the reboot fails.
- **Task tags.** `CreateReplaceRootVolumeTask` sets `TagSpecifications` on the task with the same tags Karpenter puts on the instances it launches ([`GetTags`](https://github.com/aws/karpenter-provider-aws/blob/eba4e8a7/pkg/utils/utils.go#L100-L123): `kubernetes.io/cluster/<cluster>`, `eks:eks-cluster-name`, `karpenter.sh/nodepool`, `karpenter.k8s.aws/ec2nodeclass` and the EC2NodeClass `spec.tags`).
  Task lookups only count tasks that carry this cluster's tags, so a task an operator created by hand never decides a drift answer.
- **Batched task lookups.** Each lookup names one instance, and a batcher merges the lookups that arrive together (up to 200 instances) into one paged `DescribeReplaceRootVolumeTasks` call with all their IDs in the `instance-id` filter.
  The latest task per instance is cached for steps 3 and 4, and an unfinished one is described again at most every 15 seconds.
  `instance-id` is the only filter the [API](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeReplaceRootVolumeTasks.html) takes, so the cluster tag check runs on the returned tasks, and the call pages at up to 50 tasks.
  A NodeClaim without a `Rebooting` condition has never had a Karpenter task, so it needs no lookup.
  `UnauthorizedOperation` from the call counts as no tasks: repair also reboots nodes, and an account that reboots unhealthy nodes may not have the permission.
  Swaps only start when the authorization check found it.
  A finished task cannot change, so it is not described again.
  `CloudProvider.Reboot` still describes the one instance right before it creates a task, because that lookup, not the `ClientToken`, is what finds a running task: EC2 does not always reject a reused token whose parameters changed, for example when the EC2NodeClass AMI drifts again between retries.
- **Task parameters.** `DeleteReplacedRootVolume=true`, so successful swaps do not leak the original root volume (failed ones can, see [Edge Cases](#edge-cases)).
  `ClientToken` is the SHA-256 hex digest of `operationID`: core's `operationID` is about 93 characters (`<NodeClaim UID>-<request time in ns>-<boot ID>`) and EC2 allows 64, and the digest is exactly 64 characters and the same on every retry.
