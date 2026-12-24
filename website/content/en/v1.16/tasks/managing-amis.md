---
title: "Managing AMIs"
linkTitle: "Managing AMIs"
description: >
  Task for managing AMIs in Karpenter
---

{{% alert title="Important" color="warning" %}}
Karpenter __heavily recommends against__ opting-in to use an `amiSelectorTerm` with `@latest` unless you are doing this in a pre-production environment or are willing to accept the risk that a faulty AMI may cause downtime in your production clusters. In general, if using a publicly released version of a well-known AMI type (like AL2, AL2023, or Bottlerocket), we recommend that you pin to a version of that AMI and deploy newer versions of that AMI type in a staged approach when newer patch versions are available.

```yaml
amiSelectorTerms:
  - alias: al2023@v20240807
```

More details are described in [Controlling AMI Replacement]({{< relref "#controlling-ami-replacement" >}}) below.
{{% /alert %}}

Understanding how Karpenter assigns AMIs to nodes can help ensure that your workloads will run successfully on those nodes and continue to run if the nodes are upgraded to newer AMIs.
Below we describe how Karpenter assigns AMIs to nodes when they are first deployed and how newer AMIs are assigned later when nodes are spun up to replace old ones.
Later, it describes the options you have to assert control over how AMIs are used by Karpenter for your clusters.

Features for managing AMIs described here should be considered as part of the larger upgrade policies that you have for your clusters.
See [How do I upgrade an EKS Cluster with Karpenter]({{< relref "../faq/#how-do-i-upgrade-an-eks-cluster-with-karpenter" >}}) for details on this process.

## How Karpenter assigns AMIs to nodes

Here is how Karpenter assigns AMIs nodes:

* When you create an `EC2NodeClass`, you are required to specify [`amiSelectorTerms`]({{< relref "../concepts/nodeclasses/#specamiselectorterms" >}}). [`amiSelectorTerms`]({{< relref "../concepts/nodeclasses/#specamiselectorterms" >}}) allow you to select on AMIs that can be spun-up by this EC2NodeClass based on tags, id, name, or an alias. Multiple AMIs may be specified, and Karpenter will choose the newest compatible AMI when spinning up new nodes.
* Some `amiSelectorTerm` types are static and always resolve to the same AMI (e.g. `id`). However, some are dynamic and may resolve to different AMIs over time. Examples of dynamic types include `alias`, `tags`, and `name` (when using a wildcard). For example, if you specify an `amiSelectorTerm` with an `alias` set to `@latest` (e.g. `al2023@latest`, `al2@latest`, or `bottlerocket@latest`), Karpenter will use the _latest_ release for that AMI type when spinning up a new node.
* When a node is replaced, Karpenter checks to see if a newer AMI is available based on your `amiSelectorTerms`. If a newer AMI is available, Karpenter will automatically use the new AMI to spin up the new node. __In particular, if you are using a dynamic `amiSelectorTerm` type, you may get a new AMI deployed to your environment without having properly tested it.__

Whenever a node is replaced, the replacement node will be launched using the newest AMI based on your `amiSelectorTerms`. Nodes may be replaced due to manual deletion, or any of Karpenter's automated methods:
- [**Expiration**]({{< relref "../concepts/disruption/#expiration" >}}): Automatically initiates replacement at a certain time after the node is created.
-  [**Consolidation**]({{< relref "../concepts/disruption/#consolidation" >}}): If Karpenter detects that a cheaper node can be used to run the same workloads, Karpenter may replace the current node automatically.
- [**Drift**]({{< relref "../concepts/disruption/#drift" >}}): If a node's state no longer matches the desired state dictated by the `NodePool` or `EC2NodeClass`, it will be replaced, including if the node's AMI no longer matches the latest AMI selected by the `amiSelectorTerms`.
- [**Interruption**]({{< relref "../concepts/disruption/#interruption" >}}): Nodes are sometimes involuntarily disrupted by things like Spot interruption, health changes, and instance events, requiring new nodes to be deployed.

See [**Automated Methods**]({{< relref "../concepts/disruption/#automated-graceful-methods" >}}) for details on how Karpenter uses these automated actions to replace nodes.

The most relevant automated disruption method is [**Drift**]({{< relref "../concepts/disruption/#drift" >}}), since it is initiated when a new AMI is selected-on by your `amiSelectorTerms`. This could be due to a manual update (e.g. a new `id` term was added), or due to a new AMI being resolved by a dynamic term.

If you're using an `alias` with the `latest` pin (e.g. `al2023@latest`), Karpenter periodically checks for new AMI releases. Since AMI releases are outside your control, this could result in new AMIs being deployed before they have been properly tested in a lower environment. This is why we **strongly recommend** using version pins in production environments when using an alias (e.g. `al2023@v20240807`).

{{% alert title="Important" color="warning" %}}
If you are new to Karpenter, you should know that the behavior described here is different than you get with Managed Node Groups (MNG). MNG will always use the assigned AMI when it creates a new node and will never automatically upgrade to a new AMI when a new node is required. See [Updating a Managed Node Group](https://docs.aws.amazon.com/eks/latest/userguide/update-managed-node-group.html) to see how you would manually update MNG to use new AMIs.
{{% /alert %}}

## Controlling AMI Replacement

Karpenter's automated node replacement functionality in tandem with the `EC2NodeClass` gives you a lot of flexibility to control the desired state of nodes on your cluster. For example, you can opt-in to AMI auto-upgrades using `alias` set to `@latest`; however, this has to be weighed heavily against the risk of newer versions of an AMI breaking existing applications on your cluster. Alternatively, you can choose to pin your AMIs in your production clusters to avoid the risk of breaking changes; however, this has to be weighed against the management cost of testing new AMIs in pre-production and keeping up with the latest AMI versions.

Karpenter offers you various controls to ensure you don't take on too much risk as you rollout new versions of AMIs to your production clusters. Below shows how you can use these controls:

* [Pinning AMIs]({{< relref "#pinning-amis" >}}): If workloads require a particluar AMI, this control ensures that it is the only AMI used by Karpenter. This can be used in combination with [Testing AMIs]({{< relref "#testing-amis" >}}) where you lock down the AMI in production, but allow the newest AMIs in a test cluster while you test your workloads before upgrading production.
* [Testing AMIs]({{< relref "#testing-amis" >}}): The safest way for ensuring that a new AMI doesn't break your workloads is to test it before putting it into production. This takes the most effort on your part, but most effectively models how your workloads will run in production, allowing you to catch issues ahead of time. Note that you can sometimes get different results from your test environment when you roll a new AMI into production, since issues like scale and other factors can elevate problems you might not see in test. Combining this with other controls like [Using Disruption Budgets]({{< relref "#using-disruption-budgets" >}}) can allow you to catch problems before they impact your whole cluster.
* [Using Disruption Budgets]({{< relref "#using-disruption-budgets" >}}): This option can be used as a way of mitigating the scope of impact if a new AMI causes problems with your workloads. With Disruption budgets you can slow the pace of upgrades to nodes with new AMIs or make sure that upgrades only happen during selected dates and times (using `schedule`). This doesn't prevent a bad AMI from being deployed, but it allows you to control when nodes are upgraded, and gives you more time to respond to rollout issues.
* [Updating AMIs In Place]({{< relref "#updating-amis-in-place" >}}): With `amiDriftAction: ReplaceRootVolume`, drifted nodes keep their instance and only their root volume is replaced from the new AMI. This keeps instance-store data and capacity reservations, at the cost of a longer pod outage per node, since no replacement is launched first.

### Pinning AMIs

When you configure the [**EC2NodeClass**]({{< relref "../concepts/nodeclasses" >}}), you are required to configure which AMIs you want Karpenter to select on using the `amiSelectorTerms` field. When pinning to a specific `id`, `name`, `tags` or an `alias` that contains a fixed version, Karpenter will only select on a single AMI and won't automatically upgrade your nodes to a new version of an AMI. This prevents a new and potentially untested AMI from replacing existing nodes when those nodes are terminated.
).

{{% alert title="Note" color="primary" %}}
Pinning an AMI to an `alias` type with a fixed version _will_ pin the AMI so long as your K8s control plane version doesn't change. Unlike `id` and `name` types, specifying a version `alias` in your `amiSelectorTerms` will cause Karpenter to consider the K8s control plane version of your cluster when choosing the AMI. If you upgrade your Kubernetes cluster while using this alias type, Karpenter _will_ automatically drift your nodes to a new AMI that still matches the AMI version but also matches your new K8s control plane version.
{{% /alert %}}

These examples show three different ways to identify the same AMI:

```yaml
# Using alias
# Pinning to this fixed version alias will pull this version of the AMI,
# matching the K8s control plane version of your cluster
amiSelectorTerms:
- alias: al2023@v20240219
```

```yaml
# Using name
# This will only ever select the AMI that contains this exact name
amiSelectorTerms:
- name: al2023-ami-2023.3.20240219.0-kernel-6.1-x86_64
```

```yaml
# Using id
# This will only ever select this specific AMI id
amiSelectorTerms:
- id: ami-052c9ea013e6e3567
```

```yaml
# Using tags
# You can use a CI/CD system to test newer versions of an AMI
# and automatically tag them as you validate that they are safe to upgrade to
amiSelectorTerms:
- tags:
    karpenter.sh/discovery: "${CLUSTER_NAME}"
    environment: prod
```

See the [**spec.amiSelectorTerms**]({{< relref "../concepts/nodeclasses/#specamiselectorterms" >}}) section of the NodeClasses page for details.
Keep in mind, that this could prevent you from getting critical security patches when new AMIs are available, but it does give you control over exactly which AMI is running.

### Testing AMIs

Instead of avoiding AMI upgrades, you can set up test clusters where you can try out new AMI releases before they are put into production. For example, you could have:

* **Test clusters**: On lower environment clusters, you can run the latest AMIs e.g. `al2023@latest`, `al2@latest`, `bottlerocket@latest`, for your workloads in a safe environment. This ensures that you get the latest patches for AMIs where downtime to applications isn't as critical and allows you to validate patches to AMIs before they are deployed to production.

* **Production clusters**: After you've confirmed that the AMI works in your lower environments, you can pin the latest AMIs to be deployed in your production clusters to roll out the AMI. Refer to [Pinning AMIs]({{< relref "#pinning-amis" >}}) for how to choose a particular AMI by `alias`, `name` or `id`. Remember that it is still best practice to gradually roll new AMIs into your cluster, even if they have been tested. So consider implementing that for your production clusters as described in [Using Disruption Budgets]({{< relref "#using-disruption-budgets" >}}).

### Using Disruption Budgets

To reduce the risk of entire workloads being immediately degraded when a new AMI is deployed, you can enable Karpenter's [**Node Disruption Budgets**]({{< relref "#node-disruption-budgets" >}}) as well as ensure that you have [**Pod Disruption Budgets**]({{< relref "#pod-disruption-budgets" >}}) configured for applications on your cluster. Below provides more details on how to configure each.

#### Node Disruption Budgets

[Disruption Budgets]({{< relref "../concepts/disruption/#nodepool-disruption-budgets" >}}) limit when and to what extent nodes can be disrupted. You can prevent disruption based on nodes (a percentage or number of nodes that can be disrupted at a time) and schedule (excluding certain times from disrupting nodes).
You can set Disruption Budgets in a `NodePool` spec. Here is an example:

```yaml
disruption:
  budgets:
  - nodes: 15%
  - nodes: "3"
  - nodes: "0"
    schedule: "0 9 * * sat,sun"
    duration: 24h
  - nodes: "0"
    schedule: "0 17 * * mon-fri"
    duration: 16h
    reasons:
      - Drifted
```

Settings for budgets in the above example include the following:

* **Percentage of nodes**: From the first `nodes` setting, only `15%` of the NodePool’s nodes can be disrupted at a time.
* **Number of nodes**: The second `nodes` setting limits the number of nodes that can be disrupted at a time to `3`.
* **Schedule**: The third `nodes` setting uses schedule to say that zero disruptions (`0`) are allowed starting at 9am on Saturday and Sunday and continues for 24 (fully blocking disruptions all day).
The format of the schedule follows the `crontab` format for identifying dates and times.
See the [crontab](https://man7.org/linux/man-pages/man5/crontab.5.html) page for information on the supported values for these fields.
* **Reasons**: The fourth `nodes` setting uses `reasons` which implies that this budget only applies to the `Drifted` disruption condition. This setting uses schedule to say that zero disruptions (`0`) are allowed starting at 5pm on Monday, Tuesday, Wednesday, Thursday, and Friday and continues for 16h (effectively blocking rolling nodes due to drift outside of working hours).

As with all disruption settings, keep in mind that avoiding updated AMIs for your nodes can result in not getting fixes for known security risks and bugs.
You need to balance that with your desire to not risk breaking the workloads on your cluster.

#### Pod Disruption Budgets

[Pod Disruption Budgets](https://kubernetes.io/docs/tasks/run-application/configure-pdb/#specifying-a-poddisruptionbudget) allow you to describe how much disruption an application can tolerate before it begins to become unhealthy. This is critical to configure for Karpenter, since Karpenter uses this information to determine if it can continue to replace nodes. Specifically, if replacing a node would cause a Pod Disruption Budget to be breached (for graceful forms of disruption e.g. Drift or Consolidation), Karpenter will not replace the node.

In a scenario where a faulty AMI is rolling out and begins causing downtime to your applications, configuring Pod Disruption Budgets is critical since this will tell Karpenter that it must stop replacing nodes until your applications become healthy again. This prevents Karpenter from deploying the faulty AMI throughout your cluster, reduces the imact the AMI has on your production applications, and gives you manually intervene in the cluster to remediate the issue.

## Updating AMIs In Place

<i class="fa-solid fa-circle-info"></i> <b>Feature State: </b> [Alpha]({{<ref "../reference/settings#aws-specific-feature-gates" >}})

By default, AMI drift replaces each node: Karpenter launches a node from the new AMI, moves pods to it and terminates the old one.
With [`amiDriftAction: ReplaceRootVolume`]({{< relref "../concepts/nodeclasses/#specamidriftaction" >}}), Karpenter instead keeps the instance and replaces only its root volume with one restored from the new AMI, using [EC2 root volume replacement](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/replace-root.html).
The controls above still apply: the new AMI comes from the same `amiSelectorTerms`, and the reboots count against `Drifted` [disruption budgets]({{< relref "#node-disruption-budgets" >}}).

### Choosing Between Replacing Nodes and Root Volumes

|                                   | `ReplaceNode` (default)                                     | `ReplaceRootVolume`                                                                                   |
|-----------------------------------|-------------------------------------------------------------|-------------------------------------------------------------------------------------------------------|
| Instance                          | New instance, possibly a different instance type             | Same instance, with its instance-store volumes, other EBS volumes and capacity reservation             |
| Pod outage                        | Short: the replacement launches first, so evicted pods can start right away | Longer: pods are drained, the instance reboots, and pods only schedule on the node again once it is `Ready` |
| Spare capacity needed             | Yes, for the replacement                                    | No                                                                                                    |
| NitroTPM state                    | New                                                         | Reset, so anything sealed to the TPM is lost                                                          |

Choose `ReplaceRootVolume` when keeping the instance matters more than pod availability during the update, for example to keep instance-store data, a capacity reservation, or an instance type that may be hard to get back.
Keep `ReplaceNode` when workloads need their replacement running before their node is drained.

{{% alert title="Warning" color="warning" %}}
Replacing the root volume resets the instance's NitroTPM state and generates new keys, so anything sealed to the TPM is lost.
For example, a Bottlerocket node that encrypts its data volume with TPM-backed storage encryption can't unlock that volume after the swap.
Bottlerocket AMIs otherwise work well with this policy: only the root volume is replaced, and the data volume keeps container images and state across the swap.
{{% /alert %}}

{{% alert title="Note" color="primary" %}}
In-place updates don't check the AMI's Kubernetes version against the node's.
Aliases resolve to AMIs for your cluster's Kubernetes version, so they never move a node to an older version.
With other `amiSelectorTerms`, don't select an AMI with an older Kubernetes minor version than your nodes run; use `ReplaceNode` for that change.
{{% /alert %}}

### Enabling In-Place Updates

1. Grant the controller role the [permissions for in-place updates]({{< relref "#permissions-for-in-place-updates" >}}).
2. Enable both feature gates: `--feature-gates InPlaceDrift=true` and `--aws-feature-gates ReplaceRootVolume=true` (Helm: `settings.featureGates.inPlaceDrift: true` and `settings.awsFeatureGates.replaceRootVolume: true`).
3. Set `amiDriftAction` on the EC2NodeClass:

   ```yaml
   apiVersion: karpenter.k8s.aws/v1
   kind: EC2NodeClass
   metadata:
     name: default
   spec:
     amiDriftAction: ReplaceRootVolume
     amiSelectorTerms:
       - alias: al2023@v20240807
   ```

4. Check that the `InPlaceUpgradeAuthorized` condition is `True` and that the AMIs report `inPlaceUpgrade.supported: true`:

   ```bash
   kubectl get ec2nodeclass default -o jsonpath='{.status.conditions[?(@.type=="InPlaceUpgradeAuthorized")].status}{"\n"}{range .status.amis[*]}{.id}{"\t"}{.inPlaceUpgrade}{"\n"}{end}'
   ```

5. Roll out a new AMI as you would otherwise, for example by changing the pinned alias version. Drifted nodes are drained and rebooted onto the new AMI as the `Drifted` budget allows.

### Which Nodes Are Updated In Place

A drifted node has its root volume replaced only when every check below passes. Otherwise it is replaced as with `ReplaceNode`, and Karpenter records an `InPlaceUpgradeFallback` event on the NodeClaim naming the target AMI and the failed check, at most once an hour for each AMI and check.

| Reason                   | Check                                                                                                                                       |
|--------------------------|---------------------------------------------------------------------------------------------------------------------------------------------|
| `NotAMIOnlyDrift`        | AMI drift is the node's only drift.                                                                                                         |
| `NoTargetAMI`            | The EC2NodeClass resolves an AMI a new node of the same instance type would launch with, so it has the node's architecture and variant (standard, NVIDIA or Neuron). |
| `ProductCodes`           | The target AMI has no AWS Marketplace product codes. Reported per AMI in [`status.amis`]({{< relref "../concepts/nodeclasses/#statusamis" >}}). |
| `SnapshotNotReadable`    | The account can create a volume from the target AMI's root snapshot. AMIs shared from another account need their snapshots shared too; launch permission on the AMI isn't enough. Reported per AMI in `status.amis`. |
| `ChecksIncomplete`       | The target AMI's checks didn't stay `Unknown` for 15 minutes. See below.                                                                             |
| The condition's reason   | The EC2NodeClass `InPlaceUpgradeAuthorized` condition isn't `False`, for example `DescribeReplaceRootVolumeTasksUnauthorized`.              |
| `InstanceNotRunning`     | The instance is running.                                                                                                                    |
| `BareMetal`              | The instance type isn't bare metal.                                                                                                         |
| `InstanceProductCodes`   | The instance has no AWS Marketplace product codes.                                                                                          |
| `BootMode`               | When the AMI requires `uefi` or `legacy-bios`, it matches the instance's current boot mode.                                                 |
| `InstanceNitroTPM`       | When the instance has NitroTPM enabled, the AMI supports NitroTPM.                                                                          |
| `ENA`                    | When the instance has ENA enabled, the AMI supports ENA.                                                                                    |
| `SriovNet`               | When the instance uses enhanced networking with the Intel 82599 VF interface, the AMI supports it.                                          |
| `UsageOperation`         | The AMI has the instance's billing information, such as `RunInstances` for Linux/UNIX on both.                                             |
| `PreviousAttemptFailed`  | Karpenter's last replacement of the node's root volume, toward any AMI, didn't fail.                                                       |

Drifted nodes wait, rather than being replaced, while:

- The target AMI's checks haven't run yet, or report `Unknown` because a call such as `DescribeSnapshots` failed or was throttled. If they still can't complete after 15 minutes, the AMI reports `ChecksIncomplete` with a `message` naming the check, and drifted nodes are replaced.
- The node's availability zone has an active zonal shift.

The AMI checks run again every time Karpenter refreshes the EC2NodeClass AMIs, so an AMI moves back to `supported: true` once the problem is fixed.

### What Happens During an Update

1. Disruption selects the node within the `Drifted` budget, then taints and drains it, honoring Pod Disruption Budgets and the node's `terminationGracePeriod`. No replacement is launched.
2. Karpenter checks the node again, since the EC2NodeClass or the instance may have changed during the drain.
3. Karpenter creates a replace root volume task. EC2 restores a new root volume from the AMI, attaches it and reboots the instance.
4. The node has 20 minutes from the start of the replacement to boot again and become `Ready`.

The node counts against the `Drifted` [disruption budget]({{< relref "../concepts/disruption/#nodepool-disruption-budgets" >}}) from the drain until it is initialized again.
While EC2 reports the task as unfinished, the NodeClaim keeps its `Drifted` condition and drift doesn't disrupt it again.

| Outcome | What Karpenter does |
|---------|---------------------|
| The task succeeds and the node becomes `Ready`. | Updates the NodeClaim's `status.imageID` to the new AMI. EC2 deletes the replaced root volume. |
| A check fails after the drain, or EC2 rejects the request. | Fails the reboot and replaces the drained node. It never falls back to a plain reboot. The NodeClaim's `RebootFailed` event names the cause after `replacing root volume`, as listed below. |
| The replacement can't start within 5 minutes of the drain, for example because EC2 keeps throttling it. | Fails the reboot and replaces the drained node. |
| The node doesn't become `Ready` within 20 minutes. | Deletes the NodeClaim, so the node is replaced. A task EC2 leaves `pending`, for example when the controller role can't use the AMI's KMS key, ends the same way. Nodes that use [`instanceStorePolicy: RAID0`]({{< relref "../concepts/nodeclasses/#specinstancestorepolicy" >}}) on older AL2023 AMIs can hit this; see [Node doesn't become Ready after its root volume is replaced]({{<ref "../troubleshooting#node-doesnt-become-ready-after-its-root-volume-is-replaced" >}}). |
| The task fails and the instance boots its original root volume. | Replaces the node through drift (`PreviousAttemptFailed`). |
| The task fails after EC2 detached the root volume (`failing-detached`). | The instance is unreachable until EC2 fails the task, about 30 minutes later. Karpenter replaces the node as soon as EC2 reports `failing-detached` and records a `RootVolumeReplacementDetached` event. EC2 reattaches the original root volume with `DeleteOnTermination` set to `false`, so it is left behind; see [Root volume left behind after a failed replacement]({{<ref "../troubleshooting#root-volume-left-behind-after-a-failed-replacement" >}}). |
| The task is still unfinished 2 hours after the reboot ended. | Records a `RootVolumeReplacementStuck` event and treats the task as failed, so a node that is still drifted is replaced. Its original root volume may be left behind. |

The cause in a `RebootFailed` event is one of:

- `NoLongerDrifted`: the node is no longer drifted, for example because the EC2NodeClass was reverted.
- `NodeClassNotFound`: the EC2NodeClass was deleted.
- `ReplaceNodeAction`: the action was switched to `ReplaceNode`, or a feature gate was disabled, after the drain.
- The reason of a check that now fails, from the table above.
- `PreviousAttemptFailed` or `RootVolumeDetached`: this replacement's task failed.
- `CreateReplaceRootVolumeTaskUnauthorized`, `CreateTagsUnauthorized` or `DescribeReplaceRootVolumeTasksUnauthorized`: the controller role is missing a [permission]({{< relref "#permissions-for-in-place-updates" >}}).
- EC2's error code, when EC2 rejects the request for another reason.

### Permissions for In-Place Updates

The statements from [`AllowScopedReplaceRootVolume`]({{<ref "../reference/cloudformation#allowscopedreplacerootvolume" >}}) through `AllowScopedReplaceRootVolumeTaskTagging`, and `DescribeReplaceRootVolumeTasks` and `DescribeSnapshots` in [`AllowRegionalReadActions`]({{<ref "../reference/cloudformation#allowregionalreadactions" >}}), grant what in-place updates need.
Karpenter tags each replace root volume task, and the new root volume, like the instances it launches, so IAM policies can scope them by the same tags.

| Permission | Used to | When it is missing |
|------------|---------|--------------------|
| `ec2:CreateReplaceRootVolumeTask` | Start each replacement. | Karpenter doesn't dry run this call, since that would need a running instance. The real call after the drain is denied, the reboot fails with `CreateReplaceRootVolumeTaskUnauthorized`, and the node is replaced. Each node drifting to a new AMI repeats this until the permission is granted. |
| `ec2:CreateTags` for `CreateReplaceRootVolumeTask` | Tag the task and the new root volume on create. | As above, with `CreateTagsUnauthorized`. |
| `ec2:DescribeReplaceRootVolumeTasks` | Follow each replacement to its outcome. | `InPlaceUpgradeAuthorized` is `False` and drifted nodes are replaced. When a real call is denied, drifted nodes Karpenter is tracking are replaced too, including a node whose root volume is being replaced, and Karpenter calls it again after 5 minutes. |
| `ec2:DescribeSnapshots` | Find AMIs whose root snapshot the account can't read, before draining any node. | AMIs report `Unknown` with the message `not authorized to call ec2:DescribeSnapshots`, then `ChecksIncomplete` after 15 minutes, so drifted nodes are replaced. |

AMIs whose root snapshot is encrypted with a customer managed KMS key also need the controller role to be allowed to use that key, as launching from them does; see the key policy in [Node terminates before ready on failed encrypted EBS volume]({{<ref "../troubleshooting#node-terminates-before-ready-on-failed-encrypted-ebs-volume" >}}).
Without it, EC2 accepts the task but leaves it `pending`: the instance doesn't reboot, neither `InPlaceUpgradeAuthorized` nor the AMI checks report it, and the drained node is replaced when it isn't `Ready` 20 minutes after the replacement started.
AMIs encrypted with the AWS managed key `aws/ebs` need nothing more.

Karpenter reports whether it may replace root volumes in the EC2NodeClass `InPlaceUpgradeAuthorized` [status condition]({{< relref "../concepts/nodeclasses/#statusconditions" >}}), from a `DryRun` call to `DescribeReplaceRootVolumeTasks`.
The condition isn't part of `Ready`, so a missing permission never blocks launches.
Only `False` stops in-place updates, including for a drained node whose reboot was already committed.

- `True`: the dry run passed. Karpenter makes this call once every 30 minutes, shared by every EC2NodeClass, and with no instance.
- `False`: the dry run was denied. The `reason` and `message` name the call, for example `DescribeReplaceRootVolumeTasksUnauthorized`.
- `Unknown`: the dry run couldn't complete (`DryRunFailed`) and is retried after a minute, or dry runs are disabled with `--disable-dry-run` (`DryRunDisabled`).

### Monitoring In-Place Updates

| Event | Object | Meaning |
|-------|--------|---------|
| `InPlaceUpgradeInactive` | EC2NodeClass | `amiDriftAction` is `ReplaceRootVolume` but a feature gate is disabled, so drifted nodes are replaced. Recorded at most hourly. |
| `InPlaceUpgradeFallback` | NodeClaim | A drifted node is replaced instead of having its root volume replaced. Names the target AMI and the failed check. |
| `RebootFailed` | NodeClaim | A committed replacement failed, so the drained node is replaced. Names the cause. |
| `RootVolumeReplacementDetached` | NodeClaim | The task left the instance without a root volume, so the node is replaced. |
| `RootVolumeReplacementStuck` | NodeClaim | The task is still unfinished 2 hours after the reboot ended, so Karpenter treats it as failed. |

In the [metrics reference]({{<ref "../reference/metrics" >}}), `karpenter_cloudprovider_root_volume_replacement_tasks_total` and `karpenter_cloudprovider_root_volume_replacement_task_duration_seconds` count replace root volume tasks and their durations by `outcome` (`succeeded`, `failed`, `failed_detached`).
`karpenter_nodes_reboots_total` and `karpenter_nodes_reboot_recovery_duration_seconds` with `reason="drifted"` count the reboots and how long nodes took to rejoin.

If nodes are replaced when you expect their root volume to be replaced, see [Troubleshooting]({{<ref "../troubleshooting#nodes-are-replaced-instead-of-having-their-root-volume-replaced-with-snapshotnotreadable" >}}).

## Follow-up

The Karpenter project continues to add features to give you greater control over AMI upgrades on your clusters.
If you have opinions about features you would like to see to manage AMIs with Karpenter, feel free to enter a Karpenter [New Issue](https://github.com/aws/karpenter-provider-aws/issues/new/choose).
