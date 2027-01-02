## Examples

Checkout example NodePool, EC2NodeClass and workload specs to demo with Karpenter.

## Usage:

The specs in `v1/` expect a `CLUSTER_NAME` environment variable to be set to your cluster name. Replace `my-cluster` with your cluster name, then use the following commands to substitute the environment variable and `kubectl apply` to your cluster:

```
export CLUSTER_NAME=my-cluster
envsubst '$CLUSTER_NAME' < v1/spot.yaml | kubectl apply -f -
```
