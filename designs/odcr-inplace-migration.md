# In-place ODCR Migration RFC

## Overview

Today Karpenter only uses On-Demand Capacity Reservations (ODCRs) for new launches. Running on-demand nodes never move into a newly selected or newly freed ODCR, so the customer pays for idle reserved slots and for their on-demand nodes at the same time.

With migration, Karpenter moves running on-demand nodes into a selected ODCR in place, with EC2 `ModifyInstanceCapacityReservationAttributes`. No pods or nodes restart.

We assume customers care most about billing (a node that fits a selected ODCR is billed against it soon) and time to re-cover (after an ODCR expires or is cancelled, its nodes move into another compatible ODCR).

![Old vs new chain of events for the reservation label controller](./images/odcr-inplace-migration-label-controller.png)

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

The NodeClaim gets `CapacityReservationMigrationCompleted`. If the controller can't call Modify, the EC2NodeClass gets a Warning `CapacityReservationMigrationUnauthorized`.

## Design Requirements

1. No workload or node disruption.
2. A node moves within a documented time of a slot becoming usable, when the EC2NodeClass selects the ODCR, the NodePool and every pod on the node accept its labels, and the instance matches its type, zone, platform and tenancy.
3. The `reserved` label never leads EC2 coverage.
4. Rolling back to any supported release doesn't disrupt migrated nodes.
5. Clusters in one account behave well despite shared EC2 API limits.
6. No new API field. Reuse NodePool requirements and EC2NodeClass selector terms.

## Design Decisions

1. **On by default once the gate graduates, with no opt-out field.** Customers opt in per ODCR through selectors.
2. **Label after coverage, no taint.** A failed, ambiguous or slow Modify leaves the node `on-demand`. An orphan that moves into another ODCR goes `reserved`, `on-demand`, `reserved` over a minute or two, since the `capacitytype` controller demotes it first. A pod that requires `on-demand` can land on the node while it moves; pod constraints apply at launch, not for the node's lifetime.
3. **Don't coordinate with provisioning or consolidation.** Free slots go first come, first served, as in EC2 today.
4. **A separate controller, and nothing else changes.** `capacityreservation.migration` is registered only with the `ReservedCapacityMigration` and `ReservedCapacity` gates on. The `capacitytype` controller is unchanged and still demotes nodes EC2 no longer covers. With the gate off, Karpenter behaves exactly as it does today.
5. **Only relabel nodes Karpenter moved.** Before each Modify the controller sets the NodeClaim annotation `karpenter.k8s.aws/capacity-reservation-migrated` to the target, and relabels only when EC2 covers the node with that ODCR. The annotation stays while EC2 covers the node, so if a stale read demotes it, the next pass relabels it. A node someone re-targeted by hand keeps upstream's labels. The annotation survives restarts and costs one NodeClaim patch per move, with no EC2 call or IAM change.
6. **Rollback safe.** Modify sends `capacity-reservations-only` plus the target, the same shape as a reserved launch, so every release classifies a migrated node as `reserved`. This is the main assumption: EC2 reports `capacity-reservations-only` after the Modify (FINDINGS #2, checked by the e2e journey).

## How it works

The controller runs every minute, and 5 s after a pass that made Modify calls. Each pass:

1. Reads all NodeClaims and one DescribeInstances snapshot. Only initialized NodeClaims labeled `on-demand` are considered, and none whose NodeClaim, NodePool or EC2NodeClass is being deleted.
2. Relabels a node `reserved` when EC2 covers it with the ODCR in its annotation, the EC2NodeClass selects it and the NodePool allows the labels.
3. Leaves alone a node whose target ODCR is live. EC2 covers it once a slot frees and rejects re-targeting it elsewhere (FINDINGS #13). A node whose target is gone is an orphan and can move.
4. Takes nodes oldest first, and the compatible ODCR with a free slot that ends last, preferring no end date, then by ID. ODCRs ending within 1 h are skipped. A node moves only if its NodePool and every pod on it accept the ODCR's labels.
5. Calls Modify, at most 2 per second, and counts the slot as taken, as a launch does. The instance is left alone for 5 min after the call, so a lagging DescribeInstances can't cause a second move.

Errors: a denied call holds the node for 5 min and ends the pass, so a missing permission costs one call per minute. A throttled call ends the pass. Any other error holds the node for 5 min. A 4xx means EC2 didn't apply the call, so the annotation is removed; after a 5xx, throttle or timeout it stays, since EC2 may have applied it.

## Failure modes

| What happens | Effect | Signal |
| --- | --- | --- |
| IAM action missing or tag condition too narrow | Modify denied, no label changes, one call per minute | `CapacityReservationMigrationUnauthorized`, `attempts_total{result="unauthorized"}` |
| A pod that requires `on-demand` lands mid-move | Node relabeled `reserved` after coverage, pod keeps running | None |
| ODCR shared between clusters or NodePools | A moving node can take a slot another expected | ODCR `AvailableInstanceCount` |
| Gate off or rollback mid-move | Node EC2 covers later stays `on-demand` until the gate is back on | Labels lag billing, the safe direction |
| EC2 Modify error or timeout | Node held 5 min; the next DescribeInstances shows whether EC2 applied it | `attempts_total{result="error"}` |
| DescribeInstances or Kubernetes API down | Pass skipped or that node retried | None; running nodes never depend on the controller |

Metrics, only with the gate on: `attempts_total{result}`, `coverage_duration_seconds{case}` (from the first pass that finds a free compatible slot, `on_demand`, or that sees EC2 no longer covers the node, `orphaned`, to the relabel; restarted when the move stops being possible, and accurate to about the 1 min pass interval) and `ineligible{reason}`.

## Testing

- **Unit:** a differential table where spot, on-demand, reserved, hand re-targeted, open, waiting and orphaned nodes match upstream with the gate off, and only on-demand and orphaned nodes move with it on; the eligibility matrix; relabel only after coverage and after a restart; a live full target waits; denied, throttled and failed calls, DescribeInstances lag, and pacing.
- **Mutation checks:** relabeling before coverage, relabeling hand re-targeted nodes, re-targeting a live full target, pods blocking the relabel, registering with the gate off, and an ungated hand re-target branch in `capacityTypeFromInstance` each fail a spec.
- **E2E on real EC2** (`test/suites/capacityreservation`): one journey (not moved with the gate off, moved in place with it on, re-targeted after a cancel, kept `reserved` with the gate off and after a downgrade, with a 1 s watcher that fails if the label ever leads coverage); NodePool and pod no-fit; missing IAM.
- **Chaos and load on real EC2:** leader kills around Modify, rollback and gate off mid-move, cancels, stops and terminations mid-move, IAM deny, shared ODCRs, and up to 600 nodes. No label led coverage, no overbooking, no disruption, 0 throttled Modify calls in about 3,500.

## Rollout and rollback

Migration is behind the `ReservedCapacityMigration` AWS feature gate, off by default in alpha. It needs `ec2:ModifyInstanceCapacityReservationAttributes`, scoped to instances tagged for the cluster and a NodePool.

Turning the gate off runs exactly today's code. Migrated nodes stay covered and `reserved`, on this release and on older ones (verified on v1.15.3). Nodes caught mid-move stay `on-demand` until the gate is back on. EC2 doesn't allow moving a running instance out of an active ODCR, so a move can't be undone; the customer can replace the node.

## Impact on existing APIs

- **EC2:** one new mutating call, at most 2 per second per cluster, in the account's shared mutating bucket (5 per second refill), so two clusters migrating at once stay under it; one DescribeInstances list per pass.
- **Kubernetes API:** one NodeClaim annotation patch per move, and one label patch on the Node and NodeClaim after coverage.
- **Consolidation:** a migrated node is priced as reserved. **Drift:** targets come only from the EC2NodeClass status, so migration never causes drift.

## Open questions

- Nodes launched with preference `open` can't be moved into a targeted ODCR.
- A NodeClaim API that separates launch-time and lifetime constraints would remove the mid-move pod quirk.
- A per-cluster Modify rate setting, and a batch Modify API, for accounts with many clusters.
