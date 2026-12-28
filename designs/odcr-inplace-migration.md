# In-place ODCR Migration RFC

## Overview

Today Karpenter only uses On-Demand Capacity Reservations (ODCRs) for new launches. Running on-demand nodes never move into a newly selected or newly freed ODCR, so the customer pays for idle reserved slots and for their on-demand nodes at the same time.

With migration, Karpenter moves running on-demand nodes into a selected ODCR in place, with EC2 `ModifyInstanceCapacityReservationAttributes`. No pods or nodes restart.

We assume customers care most about billing (a node that fits a selected ODCR is billed against it soon) and time to re-cover (after an ODCR expires or is cancelled, its nodes move into another compatible ODCR).

![Reservation labels upstream today vs with the separate migration controller](./images/odcr-inplace-migration-label-controller.png)

## User Experience

1. Allow `reserved` in the NodePool and select ODCRs in the EC2NodeClass, as today.
2. A workload lands on on-demand because no ODCR fits yet.
3. Buy an ODCR that fits the node and tag it so the EC2NodeClass selects it.
4. Within about a minute Karpenter re-targets the running instance. Once EC2 reports it covered, the node is relabeled.

```
$ kubectl get nodes -L karpenter.sh/capacity-type,karpenter.k8s.aws/capacity-reservation-id
NAME                                      CAPACITY-TYPE   CAPACITY-RESERVATION-ID
ip-10-0-1-23.us-west-2.compute.internal   reserved        cr-0123456789abcdef0
```

If the ODCR is cancelled, the node is relabeled `on-demand` within a minute and keeps running, then moves to another selected ODCR with a free slot.

The NodeClaim gets `CapacityReservationMigrationCompleted`. A failed move emits a Warning `CapacityReservationMigrationFailed`. When the controller can't call Modify, it goes on the EC2NodeClass and names the missing permission. For any other failed call except a throttle, it goes on the NodeClaim with the target and the EC2 error code.

## Design Requirements

1. No workload or node disruption.
2. A node moves within a documented time of a slot becoming usable, when the EC2NodeClass selects the ODCR, the NodePool and every pod on the node accept its labels, and the instance matches its type, zone, platform and tenancy.
3. The `reserved` label never leads EC2 coverage.
4. Rolling back to any supported release doesn't disrupt migrated nodes.
5. Clusters in one account behave well despite shared EC2 API limits.
6. No new API field. Reuse NodePool requirements and EC2NodeClass selector terms.

Non-goal: scheduling races. Pods and DaemonSets are checked before the move; one that's scheduled or created while the node moves can be affected by the relabel.

## Design Decisions

1. **On by default once the gate graduates, with no opt-out field.** Customers opt in per ODCR through selectors.
2. **Label after coverage, no taint.** A failed, ambiguous or slow Modify leaves the node `on-demand`. An orphan that moves into another ODCR goes `reserved`, `on-demand`, `reserved` over a minute or two, since the `capacitytype` controller demotes it first. A pod that requires `on-demand` can land on the node while it moves. Scheduling races like this are a non-goal: the relabel goes ahead, so a DaemonSet pod like that is deleted, and any other one is rejected by kubelet on its next restart.
3. **Don't coordinate with provisioning or consolidation.** Free slots go first come, first served, as in EC2 today.
4. **A separate controller, and nothing else changes.** `capacityreservation.migration` is registered only with the `ReservedCapacityMigration` and `ReservedCapacity` gates on. The `capacitytype` controller is unchanged and still demotes nodes EC2 no longer covers. With the gate off, Karpenter behaves exactly as it does today.
5. **Only relabel nodes Karpenter moved.** Before each Modify the controller sets the NodeClaim annotation `karpenter.k8s.aws/capacity-reservation-migrated` to the target, and relabels only when EC2 covers the node with that ODCR. The annotation stays while EC2 covers the node, so if a stale read demotes it, the next pass relabels it. A node someone re-targeted by hand keeps upstream's labels. The annotation survives restarts and costs one NodeClaim patch per move, with no EC2 call or IAM change.
6. **Rollback safe.** Modify sends `capacity-reservations-only` plus the target, the same shape as a reserved launch, so every release classifies a migrated node as `reserved`. This is the main assumption: EC2 reports `capacity-reservations-only` after the Modify, checked by the e2e journey.

## How it works

The controller runs every minute, and 5 s after a pass that made Modify calls. Each pass:

1. Reads all NodeClaims and one DescribeInstances snapshot. Only initialized NodeClaims labeled `on-demand` are considered, and none whose NodeClaim, NodePool or EC2NodeClass is being deleted.
2. Relabels a node `reserved` when EC2 covers it with the ODCR in its annotation, the EC2NodeClass selects it and the NodePool allows the labels.
3. Leaves alone a node whose target ODCR is live, and counts it in `ineligible{reason="waiting_for_target"}`. EC2 covers it once a slot frees and rejects re-targeting it elsewhere. A node whose target is gone is an orphan and can move.
4. Takes nodes oldest first, and the compatible ODCR with a free slot that ends last, preferring no end date, then by ID. ODCRs ending within 1 h are skipped. A node moves only if its NodePool and every pod on it accept the ODCR's labels (a DaemonSet pod by its DaemonSet's template), and no DaemonSet that tolerates its taints would start running on it once it's labeled `reserved`. Nodes that aren't `Ready` or are cordoned are skipped.
5. Re-reads the target's free count by ID right before each Modify, skipping the 1 min cache. If it's 0, re-reads the next compatible ODCR in the same order, and skips the node only when none has room. The 2 per second limit covers each node's first re-read and its Modify; a fallback re-read goes out right away, and a node can fall past at most as many ODCRs as its EC2NodeClass selects. EC2 accepts a Modify into a full ODCR and queues the node, so this keeps queueing rare. The re-read only ever lowers the cached count, since EC2 can lag the pass's own moves.
6. Calls Modify, at most 2 per second, and counts the slot as taken, as a launch does. The instance is left alone for 5 min after the call, so a lagging DescribeInstances can't cause a second move.

Errors: a denied call holds the node for 5 min, warns on the EC2NodeClass and ends the pass, so a missing permission costs one call per minute. A throttled call or a failed re-read ends the pass, with no event. Any other error holds the node for 5 min and warns on the NodeClaim, at most once per 5 min. A 4xx means EC2 didn't apply the call, so the annotation is removed; after a 5xx, throttle or timeout it stays, since EC2 may have applied it.

## Failure modes

| What happens | Effect | Signal |
| --- | --- | --- |
| IAM action missing or tag condition too narrow | Modify denied, no label changes, one call per minute | `CapacityReservationMigrationFailed` on the EC2NodeClass, `attempts_total{result="unauthorized"}` |
| A pod that requires `on-demand` lands mid-move, or a DaemonSet appears that would start on the node once it's `reserved` | Node relabeled `reserved` after coverage; a DaemonSet pod like that is deleted, any other is rejected on the next kubelet restart | Scheduling race, a documented non-goal |
| A DaemonSet would start on the node once it's `reserved` | Node not moved, `ineligible{reason="daemonset_incompatible"}` | Its pod could need room the node lacks and preempt workloads |
| ODCR shared between clusters or NodePools | A moving node can take a slot another expected | ODCR `AvailableInstanceCount` |
| Another cluster or tool fills the ODCR between the re-read and the Modify | The node is queued: billed and labeled `on-demand` until a slot frees, the ODCR ends, or consolidation replaces it | `ineligible{reason="waiting_for_target"}` |
| Gate off or rollback mid-move | Node EC2 covers later stays `on-demand` until the gate is back on | Labels lag billing, the safe direction |
| EC2 Modify error or timeout | Node held 5 min; the next DescribeInstances shows whether EC2 applied it | `CapacityReservationMigrationFailed` on the NodeClaim, `attempts_total{result="error"}` |
| DescribeInstances or Kubernetes API down | Pass skipped or that node retried | None; running nodes never depend on the controller |

Metrics, only with the gate on: `attempts_total{result}`, `coverage_duration_seconds{case}` (from the first pass that finds a free compatible slot, `on_demand`, or that sees EC2 no longer covers the node, `orphaned`, to the relabel; restarted when the move stops being possible, and accurate to about the 1 min pass interval) and `ineligible{reason}`.

## Testing

- **E2E on real EC2:** `test/suites/capacityreservation`.
- **Chaos and load on real EC2:** leader kills, rollback and gate off mid-move, cancels, IAM deny, shared ODCRs, and up to 600 nodes. No label led coverage, no node was disrupted, and no ODCR was overbooked.

## Rollout and rollback

Migration is behind the `ReservedCapacityMigration` AWS feature gate, off by default in alpha. It needs `ec2:ModifyInstanceCapacityReservationAttributes`, scoped to instances tagged for the cluster and a NodePool.

Turning the gate off runs exactly today's code. Migrated nodes stay covered and `reserved`, on this release and on older ones (verified on v1.15.3). Nodes caught mid-move stay `on-demand` until the gate is back on. EC2 doesn't allow moving a running instance out of an active ODCR, so a move can't be undone; the customer can replace the node.

## Impact on existing APIs

- **EC2:** one new mutating call, at most 2 per second per cluster. EC2 throttles each API action separately per account and Region, so every cluster in the account shares one Modify bucket (50 burst, 5 per second refill by default) and nothing else. Two clusters migrating at once stay under the refill; three or more can empty it in under a minute, which slows their moves and throttles other callers of the same API until it refills; one DescribeCapacityReservations by ID right before each Modify, plus one per full ODCR it falls past; one DescribeInstances list per pass. The re-read goes through the shared DescribeCapacityReservations batcher, so it can merge with another controller's ID lookup that lands within 100 ms. Migration's re-reads are serial, though, so in practice each one is its own call, sent up to 100 ms after it's requested.
- **Kubernetes API:** one NodeClaim annotation patch per move, and one label patch on the Node and NodeClaim after coverage.
- **Consolidation:** a migrated node is priced as reserved. **Drift:** targets come only from the EC2NodeClass status, so migration never causes drift.

## Scope: alpha, beta, later

**Alpha (this change)**

- Behind the `ReservedCapacityMigration` gate, off by default.
- Fixed constants (2 Modify per second, 1 min pass). No settings, to keep the API surface small. Knobs for API calls should come as one Karpenter-wide feature, not be added by hand per feature.
- Re-read the target's free count before each Modify.
- A separate controller that relabels only after EC2 reports coverage.
- Queueing is documented and visible in `ineligible{reason="waiting_for_target"}`.
- One cluster in one region is supported. ODCRs shared with other clusters, accounts or tools are best effort: a race there can queue a node.

**Beta**

- Single-tenant accounting always holds: subtract in-flight launches, and share slot state with provisioning and consolidation, so a move and a launch never race for the last slot in one cluster.
- Decide how to recover a queued node: a metric for how long it's been stranded, or replacing it when another ODCR has room.
- A possible remediation for a queued node: call MoveCapacityReservationInstances to move an unused slot from another selected ODCR (A) into the full ODCR (B) the instance is queued for. B then has room and EC2 covers the instance, with no node replacement. A raw EC2 probe covered a queued instance 32 s after the move, from both a targeted and an `open` source. Limits to weigh before building it:
  - Both ODCRs must be active, owned by the cluster's account and identical in instance type, platform, AZ, tenancy, placement group and end date (both unlimited, or the same timestamp). ODCRs bought at different times rarely share an end date, and shared ODCRs can't be used.
  - Karpenter would be resizing the customer's reservations, which their own tooling (Terraform, ODCR groups, budgets) may fight or not expect. It needs opt-in and the `ec2:MoveCapacityReservationInstances` permission on both ODCRs.
  - Moving A's last slot cancels A. DryRun doesn't catch an end-date mismatch.

**Later**

- An ODCR ledger, like cluster state but for reservation slots.
- Settings for the Modify rate or pass interval only as part of a Karpenter-wide way to tune API calls.
- Multi-cluster and multi-account guarantees. These depend on EC2: a Modify that fails when the ODCR is full, or a way to un-queue a running instance.
- Capacity reservation groups as targets.
