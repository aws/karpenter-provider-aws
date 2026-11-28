/*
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

package operator

import (
	kwokv1alpha1 "sigs.k8s.io/karpenter/kwok/apis/v1alpha1"
	"sigs.k8s.io/karpenter/pkg/labels"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
)

// LabelOptions returns the AWS kwok binary's label policy as a fresh list: the AWS options, followed by core kwok's
// own (the karpenter.kwok.sh domain and its keys).
func LabelOptions() []labels.Option {
	return append(v1.LabelOptions(), kwokv1alpha1.LabelOptions()...)
}
