---
title: "Monitoring Amazon EC2 API Usage"
linkTitle: "Monitoring Amazon EC2 API Usage"
description: >
  Monitor Karpenter's Amazon EC2 API call volume and request throttling, and keep it within your account's request-rate limits
---

AWS throttling can impact Karpenter's ability to manage your cluster. Karpenter calls the Amazon EC2
API to discover infrastructure and to launch and terminate nodes, and Amazon EC2 enforces
per-account, per-Region request-rate limits. When your request rate exceeds a limit, Amazon EC2
rejects the excess requests with the `RequestLimitExceeded` error (HTTP 503).

The volume of these calls is not fixed. It scales with the number of `EC2NodeClass`es and clusters
you run, how often your cluster scales up and down, and the Karpenter version you run, so a large
enough fleet can generate enough requests to be throttled. Because this volume can scale, you should
monitor it. This task describes the Amazon EC2 APIs Karpenter calls, how to observe your call volume
and throttling, how to compare that volume against your account's request-rate limits, and other best
practices.

## What Amazon EC2 APIs Karpenter calls

| API | Category | When Karpenter calls it |
|-----|----------|-------------------------|
| `CreateFleet` | Launch (hot path) | Launching nodes to satisfy pending pods |
| `CreateLaunchTemplate` | Launch (hot path) | Preparing launch configuration for new nodes |
| `RunInstances` | Validation | Karpenter calls it only as a dry-run authorization check when validating an `EC2NodeClass`. It launches nodes with `CreateFleet`, so monitor `CreateFleet` for launch volume |
| `CreateTags` | Launch (hot path) | Tagging each launched instance (fleets and launch templates are tagged in their `CreateFleet` and `CreateLaunchTemplate` requests) |
| `TerminateInstances` | Terminate | Removing nodes during consolidation, drift, or expiration |
| `RebootInstances` | Reboot | Rebooting unhealthy nodes in place during [Node Auto Repair]({{<ref "../concepts/disruption#repair-actions" >}}) with the `RebootForRepair` AWS feature gate |
| `DeleteLaunchTemplate` | Cleanup | Removing launch templates Karpenter manages |
| `DescribeSubnets` | Discovery / refresh | Resolving `subnetSelectorTerms` for each `EC2NodeClass` |
| `DescribeSecurityGroups` | Discovery / refresh | Resolving `securityGroupSelectorTerms` for each `EC2NodeClass` |
| `DescribeSecurityGroupVpcAssociations` | Diagnostics / refresh | Checking active security group VPC associations when resolved subnets and security groups belong to different VPCs |
| `DescribeImages` | Discovery / refresh | Resolving `amiSelectorTerms` for each `EC2NodeClass` |
| `DescribeCapacityReservations` | Discovery / refresh | Resolving `capacityReservationSelectorTerms` (On-Demand Capacity Reservations) |
| `DescribeInstanceTypes`, `DescribeInstanceTypeOfferings` | Discovery / refresh | Resolving available instance types and their offerings |
| `DescribeSpotPriceHistory` | Discovery / refresh | Determining spot pricing for instance type selection |
| `DescribePlacementGroups` | Discovery | Resolving placement groups referenced by an `EC2NodeClass` |
| `DescribeInstances`, `DescribeInstanceStatus` | Discovery | Reconciling the state of launched instances |
| `DescribeLaunchTemplates` | Discovery | Reconciling the launch templates Karpenter manages |

## How to observe call volume and throttling

Karpenter exposes Prometheus metrics (by default at `:8080/metrics`, configurable via `METRICS_PORT`;
see the [Metrics reference]({{< relref "../reference/metrics" >}})). The AWS SDK request metrics are
the most direct measure of Karpenter's Amazon EC2 call volume and throttling. They are labeled by
`service` (for example, `EC2`), `action` (the API operation, for example `DescribeSubnets` or
`CreateFleet`), and `code` (the HTTP status code, for example `200` for success. EC2 returns `503` for
`RequestLimitExceeded` throttling, but also for other server errors such as `Unavailable`):

* `aws_sdk_go_request_total` — total AWS SDK requests, by `service`, `action`, and `code`.
* `aws_sdk_go_request_attempt_total` — total request attempts (a single request may make multiple
  attempts when retried).
* `aws_sdk_go_request_retry_count` — number of retry attempts per request. Sustained retries are an
  early indicator of throttling, because the AWS SDK retries throttled requests before they surface
  as an error.
* `karpenter_aws_api_request_throttles_total` — request attempts that AWS throttled, by `service` and
  `action`, including attempts the SDK retried successfully. Unlike the HTTP status code, it counts
  throttling the same way for every service (for example, EC2 `RequestLimitExceeded` and SSM
  `ThrottlingException`) and doesn't include other `503` errors.
* `karpenter_aws_api_request_errors_total` — request attempts that failed with any other error, by
  `service`, `action`, and the AWS error `code` (for example, `UnauthorizedOperation`).

For example, to graph the Amazon EC2 calls Karpenter actually makes, retries included, by operation:

```
sum by (action) (rate(aws_sdk_go_request_attempt_total{service="EC2"}[5m]))
```

To graph the throttled fraction of Karpenter's Amazon EC2 request attempts (`aws_sdk_go_request_total` is labeled with each request's final status, so it misses throttled attempts that a retry resolved):

```
sum(rate(karpenter_aws_api_request_throttles_total{service="EC2"}[5m]))
  / sum(rate(aws_sdk_go_request_attempt_total{service="EC2"}[5m]))
```

To see which actions are throttled:

```
sum by (action) (rate(karpenter_aws_api_request_throttles_total[5m]))
```

### See also

* Karpenter sets a User-Agent of `karpenter.sh-<version>` on its AWS SDK clients, so you can attribute
  Amazon EC2 API events to Karpenter in
  [AWS CloudTrail](https://docs.aws.amazon.com/awscloudtrail/latest/userguide/cloudtrail-user-guide.html)
  by filtering `userAgent` for a value that begins with `karpenter.sh-`.

## How to compare against your account's Amazon EC2 API request-rate limits

Amazon EC2 API request-rate limits are enforced **per account, per Region**, and are independent for
different groups of actions (for example, the non-mutating `Describe*` actions are limited separately
from mutating actions). Review your account's applied limits with
[Service Quotas](https://docs.aws.amazon.com/servicequotas/latest/userguide/intro.html) for Amazon
EC2 in each Region where you run Karpenter, compare them against the request rate you observe from the
metrics above, and request an increase if your steady-state request rate is close to, or exceeds, your
limits. Because these limits are per account and per Region, the combined request volume of every
cluster in an account competes for the same limits.

## Best practices

### Use a multi-account architecture where clusters are isolated by account

Because request-rate limits are per account and per Region, concentrating a large number of clusters
in a single account concentrates all of their Amazon EC2 request volume against that one account's
limits. Use a multi-account architecture where clusters are isolated by account to spread the volume
across multiple accounts' limits. See the multi-account guidance in the
[AWS Well-Architected Framework](https://docs.aws.amazon.com/wellarchitected/latest/framework/welcome.html).

## Increasing refresh intervals as a workaround

{{% alert title="Warning" color="warning" %}}
Increasing these refresh intervals is a workaround, not a recommended configuration — avoid relying on
it. It reduces `Describe*` call volume only by trading away freshness: Karpenter takes longer to
observe changes such as a subnet's available IP capacity or a new AMI, and may act on stale data as a
result. Prefer the best practices above and an appropriately sized request-rate limit, and reach for
this only as a temporary measure while you address the underlying call volume.
{{% /alert %}}

Karpenter refreshes each `EC2NodeClass`'s cached subnet, security group, and AMI data from Amazon EC2
on an interval. These intervals are configurable (see the
[Settings reference]({{< relref "../reference/settings" >}})):

* `SUBNET_REFRESH_INTERVAL` — how often subnet data is refreshed (bounds `DescribeSubnets`). Defaults
  to `1m`.
* `SECURITY_GROUP_REFRESH_INTERVAL` — how often security group data is refreshed (bounds
  `DescribeSecurityGroups`). Defaults to `1m`.
* `AMI_REFRESH_INTERVAL` — how often AMI data is refreshed (bounds `DescribeImages`). Defaults to `1m`.

Increasing an interval reduces that call's steady-state rate proportionally — for example, changing an
interval from `1m` to `5m` reduces that call's rate by roughly 5x.
