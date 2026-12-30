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

package v1_test

import (
	"encoding/json"
	"fmt"
	"strings"

	"dario.cat/mergo"
	"github.com/samber/lo"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/test"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/aws/karpenter-provider-aws/pkg/apis"
	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	awstest "github.com/aws/karpenter-provider-aws/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("CEL/Validation", func() {
	var nc *v1.EC2NodeClass

	BeforeEach(func() {
		nc = &v1.EC2NodeClass{
			ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
			Spec: v1.EC2NodeClassSpec{
				AMIFamily:        &v1.AMIFamilyAL2023,
				AMISelectorTerms: []v1.AMISelectorTerm{{Alias: "al2023@latest"}},
				Role:             "role-1",
				SecurityGroupSelectorTerms: []v1.SecurityGroupSelectorTerm{
					{
						Tags: map[string]string{
							"*": "*",
						},
					},
				},
				SubnetSelectorTerms: []v1.SubnetSelectorTerm{
					{
						Tags: map[string]string{
							"*": "*",
						},
					},
				},
			},
		}
	})
	It("should succeed if just specifying role", func() {
		Expect(env.Client.Create(ctx, nc)).To(Succeed())
	})
	It("should succeed if just specifying instance profile", func() {
		nc.Spec.InstanceProfile = lo.ToPtr("test-instance-profile")
		nc.Spec.Role = ""
		Expect(env.Client.Create(ctx, nc)).To(Succeed())
	})
	It("should fail if specifying both instance profile and role", func() {
		nc.Spec.InstanceProfile = lo.ToPtr("test-instance-profile")
		Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
	})
	It("should fail if not specifying one of instance profile and role", func() {
		nc.Spec.Role = ""
		Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
	})
	DescribeTable("should accept valid enclave options",
		func(enclaveOptions *v1.EnclaveOptions) {
			nc.Spec.EnclaveOptions = enclaveOptions
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		},
		Entry("when omitted", (*v1.EnclaveOptions)(nil)),
		Entry("when enabled", &v1.EnclaveOptions{Enabled: true}),
		Entry("when disabled", &v1.EnclaveOptions{Enabled: false}),
	)
	It("should reject enclave options when enabled is omitted", func() {
		data, err := json.Marshal(nc)
		Expect(err).ToNot(HaveOccurred())
		object := map[string]any{}
		Expect(json.Unmarshal(data, &object)).To(Succeed())
		Expect(unstructured.SetNestedMap(object, map[string]any{}, "spec", "enclaveOptions")).To(Succeed())
		unstructuredNC := &unstructured.Unstructured{Object: object}
		unstructuredNC.SetGroupVersionKind(schema.GroupVersion{Group: apis.Group, Version: "v1"}.WithKind("EC2NodeClass"))
		Expect(env.Client.Create(ctx, unstructuredNC)).ToNot(Succeed())
	})
	// The typed client drops empty values through omitempty, so these terms are submitted as raw JSON
	DescribeTable("should reject selector terms with empty values",
		func(field string, term map[string]any) {
			data, err := json.Marshal(nc)
			Expect(err).ToNot(HaveOccurred())
			object := map[string]any{}
			Expect(json.Unmarshal(data, &object)).To(Succeed())
			Expect(unstructured.SetNestedSlice(object, []any{term}, "spec", field)).To(Succeed())
			unstructuredNC := &unstructured.Unstructured{Object: object}
			unstructuredNC.SetGroupVersionKind(schema.GroupVersion{Group: apis.Group, Version: "v1"}.WithKind("EC2NodeClass"))
			Expect(env.Client.Create(ctx, unstructuredNC)).ToNot(Succeed())
		},
		Entry("subnet tags", "subnetSelectorTerms", map[string]any{"tags": map[string]any{}}),
		Entry("subnet tags with a null value", "subnetSelectorTerms", map[string]any{"tags": map[string]any{"Name": nil}}),
		Entry("security group tags", "securityGroupSelectorTerms", map[string]any{"tags": map[string]any{}}),
		Entry("security group name", "securityGroupSelectorTerms", map[string]any{"name": ""}),
		Entry("capacity reservation tags", "capacityReservationSelectorTerms", map[string]any{"tags": map[string]any{}}),
		Entry("ami tags", "amiSelectorTerms", map[string]any{"tags": map[string]any{}}),
		Entry("ami name", "amiSelectorTerms", map[string]any{"name": ""}),
		Entry("ami ssmParameter", "amiSelectorTerms", map[string]any{"ssmParameter": ""}),
	)
	Context("UserData", func() {
		It("should succeed if user data is empty", func() {
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
	})
	Context("AMIDriftAction", func() {
		DescribeTable("should accept valid actions", func(action v1.AMIDriftAction) {
			nc.Spec.AMIDriftAction = lo.ToPtr(action)
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		},
			Entry("ReplaceNode", v1.AMIDriftActionReplaceNode),
			Entry("ReplaceRootVolume", v1.AMIDriftActionReplaceRootVolume),
		)
		It("should leave the action unset when it isn't specified", func() {
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
			Expect(nc.Spec.AMIDriftAction).To(BeNil())
			Expect(nc.ReplacesRootVolumeOnAMIDrift()).To(BeFalse())
		})
		It("should fail with an unknown action", func() {
			nc.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftAction("Reboot"))
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
	})
	Context("AMIFamily", func() {
		amiFamilies := []string{v1.AMIFamilyAL2, v1.AMIFamilyAL2023, v1.AMIFamilyBottlerocket, v1.AMIFamilyWindows2019, v1.AMIFamilyWindows2022, v1.AMIFamilyWindows2025, v1.AMIFamilyCustom}
		DescribeTable("should succeed with valid families", func() []interface{} {
			f := func(amiFamily string) {
				// Set a custom AMI family so it's compatible with all ami family types
				nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{ID: "ami-0123456789abcdef"}}
				nc.Spec.AMIFamily = lo.ToPtr(amiFamily)
				Expect(env.Client.Create(ctx, nc)).To(Succeed())
			}
			entries := lo.Map(amiFamilies, func(family string, _ int) any {
				return Entry(family, family)
			})
			return append([]any{f}, entries...)
		}()...)
		It("should fail with the ubuntu family", func() {
			// Set a custom AMI family so it's compatible with all ami family types
			nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{ID: "ami-0123456789abcdef"}}
			nc.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyUbuntu)
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		DescribeTable("should succeed when the amiFamily matches amiSelectorTerms[].alias", func() []any {
			f := func(amiFamily, alias string) {
				nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: alias}}
				nc.Spec.AMIFamily = lo.ToPtr(amiFamily)
				Expect(env.Client.Create(ctx, nc)).To(Succeed())
			}
			entries := lo.FilterMap(amiFamilies, func(family string, _ int) (any, bool) {
				if family == v1.AMIFamilyCustom {
					return nil, false
				}
				alias := fmt.Sprintf("%s@latest", strings.ToLower(family))
				return Entry(
					fmt.Sprintf("family %q with alias %q", family, alias),
					family,
					alias,
				), true
			})
			return append([]any{f}, entries...)
		}()...)
		DescribeTable("should succeed when the amiFamily is custom with amiSelectorTerms[].alias", func() []any {
			f := func(alias string) {
				nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: alias}}
				nc.Spec.AMIFamily = lo.ToPtr(v1.AMIFamilyCustom)
				Expect(env.Client.Create(ctx, nc)).To(Succeed())
			}
			entries := lo.FilterMap(amiFamilies, func(family string, _ int) (any, bool) {
				if family == v1.AMIFamilyCustom {
					return nil, false
				}
				alias := fmt.Sprintf("%s@latest", strings.ToLower(family))
				return Entry(
					fmt.Sprintf(`family "Custom" with alias %q`, alias),
					alias,
				), true
			})
			return append([]any{f}, entries...)
		}()...)
		DescribeTable("should fail when then amiFamily does not match amiSelectorTerms[].alias", func() []any {
			f := func(amiFamily, alias string) {
				nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: alias}}
				nc.Spec.AMIFamily = lo.ToPtr(amiFamily)
				Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
			}
			entries := []any{}
			families := lo.Reject(amiFamilies, func(family string, _ int) bool {
				return family == v1.AMIFamilyCustom
			})
			for i := range families {
				for j := range families {
					if i == j {
						continue
					}
					alias := fmt.Sprintf("%s@latest", strings.ToLower(families[j]))
					entries = append(entries, Entry(
						fmt.Sprintf("family %q with alias %q", families[i], alias),
						families[i],
						alias,
					))
				}

			}
			return append([]any{f}, entries...)
		}()...)
		It("should fail when neither amiFamily nor an alias are specified", func() {
			nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{ID: "ami-01234567890abcdef"}}
			nc.Spec.AMIFamily = nil
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
	})
	Context("Tags", func() {
		It("should succeed when tags are empty", func() {
			nc.Spec.Tags = map[string]string{}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed if tags aren't in restricted tag keys", func() {
			nc.Spec.Tags = map[string]string{
				"karpenter.sh/custom-key": "value",
				"karpenter.sh/managed":    "true",
				"kubernetes.io/role/key":  "value",
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should fail if tags contain a restricted domain key", func() {
			nc.Spec.Tags = map[string]string{
				karpv1.NodePoolLabelKey: "value",
			}
			Expect(env.Client.Create(ctx, nc)).To(Not(Succeed()))
			nc.Spec.Tags = map[string]string{
				"kubernetes.io/cluster/test": "value",
			}
			Expect(env.Client.Create(ctx, nc)).To(Not(Succeed()))
			nc.Spec.Tags = map[string]string{
				v1.EKSClusterNameTagKey: "test",
			}
			Expect(env.Client.Create(ctx, nc)).To(Not(Succeed()))
			nc.Spec.Tags = map[string]string{
				v1.LabelNodeClass: "test",
			}
			Expect(env.Client.Create(ctx, nc)).To(Not(Succeed()))
			nc.Spec.Tags = map[string]string{
				"karpenter.sh/nodeclaim": "test",
			}
			Expect(env.Client.Create(ctx, nc)).To(Not(Succeed()))
		})
	})
	Context("SubnetSelectorTerms", func() {
		It("should fail when specifying id with tags in one of several terms", func() {
			nc.Spec.SubnetSelectorTerms = []v1.SubnetSelectorTerm{
				{
					Tags: map[string]string{"test": "testvalue"},
				},
				{
					ID:   "subnet-12345749",
					Tags: map[string]string{"test": "testvalue"},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should succeed with a valid subnet selector on tags", func() {
			nc.Spec.SubnetSelectorTerms = []v1.SubnetSelectorTerm{
				{
					Tags: map[string]string{
						"test": "testvalue",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed with a valid subnet selector on id", func() {
			nc.Spec.SubnetSelectorTerms = []v1.SubnetSelectorTerm{
				{
					ID: "subnet-12345749",
				},
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should fail when subnet selector terms is set to nil", func() {
			nc.Spec.SubnetSelectorTerms = nil
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when no subnet selector terms exist", func() {
			nc.Spec.SubnetSelectorTerms = []v1.SubnetSelectorTerm{}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when a subnet selector term has no values", func() {
			nc.Spec.SubnetSelectorTerms = []v1.SubnetSelectorTerm{
				{},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when a subnet selector term has no tag map values", func() {
			nc.Spec.SubnetSelectorTerms = []v1.SubnetSelectorTerm{
				{
					Tags: map[string]string{},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when a subnet selector term has a tag map key that is empty", func() {
			nc.Spec.SubnetSelectorTerms = []v1.SubnetSelectorTerm{
				{
					Tags: map[string]string{
						"test": "",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when a subnet selector term has a tag map value that is empty", func() {
			nc.Spec.SubnetSelectorTerms = []v1.SubnetSelectorTerm{
				{
					Tags: map[string]string{
						"": "testvalue",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when the last subnet selector is invalid", func() {
			nc.Spec.SubnetSelectorTerms = []v1.SubnetSelectorTerm{
				{
					Tags: map[string]string{
						"test": "testvalue",
					},
				},
				{
					Tags: map[string]string{
						"test2": "testvalue2",
					},
				},
				{
					Tags: map[string]string{
						"test3": "testvalue3",
					},
				},
				{
					Tags: map[string]string{
						"": "testvalue4",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when specifying id with tags", func() {
			nc.Spec.SubnetSelectorTerms = []v1.SubnetSelectorTerm{
				{
					ID: "subnet-12345749",
					Tags: map[string]string{
						"test": "testvalue",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
	})
	Context("SecurityGroupSelectorTerms", func() {
		It("should fail when specifying id with tags in one of several terms", func() {
			nc.Spec.SecurityGroupSelectorTerms = []v1.SecurityGroupSelectorTerm{
				{
					Tags: map[string]string{"test": "testvalue"},
				},
				{
					ID:   "sg-12345749",
					Tags: map[string]string{"test": "testvalue"},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when specifying name with tags in one of several terms", func() {
			nc.Spec.SecurityGroupSelectorTerms = []v1.SecurityGroupSelectorTerm{
				{
					Tags: map[string]string{"test": "testvalue"},
				},
				{
					Name: "my-security-group",
					Tags: map[string]string{"test": "testvalue"},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should succeed with a valid security group selector on tags", func() {
			nc.Spec.SecurityGroupSelectorTerms = []v1.SecurityGroupSelectorTerm{
				{
					Tags: map[string]string{
						"test": "testvalue",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed with a valid security group selector on id", func() {
			nc.Spec.SecurityGroupSelectorTerms = []v1.SecurityGroupSelectorTerm{
				{
					ID: "sg-12345749",
				},
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed with a valid security group selector on name", func() {
			nc.Spec.SecurityGroupSelectorTerms = []v1.SecurityGroupSelectorTerm{
				{
					Name: "testname",
				},
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should fail when security group selector terms is set to nil", func() {
			nc.Spec.SecurityGroupSelectorTerms = nil
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when no security group selector terms exist", func() {
			nc.Spec.SecurityGroupSelectorTerms = []v1.SecurityGroupSelectorTerm{}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when a security group selector term has no values", func() {
			nc.Spec.SecurityGroupSelectorTerms = []v1.SecurityGroupSelectorTerm{
				{},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when a security group selector term has no tag map values", func() {
			nc.Spec.SecurityGroupSelectorTerms = []v1.SecurityGroupSelectorTerm{
				{
					Tags: map[string]string{},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when a security group selector term has a tag map key that is empty", func() {
			nc.Spec.SecurityGroupSelectorTerms = []v1.SecurityGroupSelectorTerm{
				{
					Tags: map[string]string{
						"test": "",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when a security group selector term has a tag map value that is empty", func() {
			nc.Spec.SecurityGroupSelectorTerms = []v1.SecurityGroupSelectorTerm{
				{
					Tags: map[string]string{
						"": "testvalue",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when the last security group selector is invalid", func() {
			nc.Spec.SecurityGroupSelectorTerms = []v1.SecurityGroupSelectorTerm{
				{
					Tags: map[string]string{
						"test": "testvalue",
					},
				},
				{
					Tags: map[string]string{
						"test2": "testvalue2",
					},
				},
				{
					Tags: map[string]string{
						"test3": "testvalue3",
					},
				},
				{
					Tags: map[string]string{
						"": "testvalue4",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when specifying id with tags", func() {
			nc.Spec.SecurityGroupSelectorTerms = []v1.SecurityGroupSelectorTerm{
				{
					ID: "sg-12345749",
					Tags: map[string]string{
						"test": "testvalue",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when specifying id with name", func() {
			nc.Spec.SecurityGroupSelectorTerms = []v1.SecurityGroupSelectorTerm{
				{
					ID:   "sg-12345749",
					Name: "my-security-group",
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when specifying name with tags", func() {
			nc.Spec.SecurityGroupSelectorTerms = []v1.SecurityGroupSelectorTerm{
				{
					Name: "my-security-group",
					Tags: map[string]string{
						"test": "testvalue",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
	})
	Context("CapacityReservationSelectorTerms", func() {
		It("should fail when specifying id with tags in one of several terms", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{
				{
					Tags: map[string]string{"test": "testvalue"},
				},
				{
					ID:   "cr-12345749",
					Tags: map[string]string{"test": "testvalue"},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should succeed with a valid capacity reservation selector on tags", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				Tags: map[string]string{
					"test": "testvalue",
				},
			}}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed with a valid capacity reservation selector on id", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				ID: "cr-12345749",
			}}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed for a valid ownerID", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				OwnerID: "012345678901",
				Tags: map[string]string{
					"test": "testvalue",
				},
			}}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should fail with a capacity reservation selector on a malformed id", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				ID: "r-12345749",
			}}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should succeed when capacity group selector terms is set to nil", func() {
			nc.Spec.CapacityReservationSelectorTerms = nil
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should fail when a capacity reservation selector term has no values", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{}}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when a capacity reservation selector term has no tag map values", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				Tags: map[string]string{},
			}}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when a capacity reservation selector term has a tag map key that is empty", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				Tags: map[string]string{
					"test": "",
				},
			}}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when a capacity reservation selector term has a tag map value that is empty", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				Tags: map[string]string{
					"": "testvalue",
				},
			}}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when the last capacity reservation selector is invalid", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{
				{
					Tags: map[string]string{
						"test": "testvalue",
					},
				},
				{
					Tags: map[string]string{
						"test2": "testvalue2",
					},
				},
				{
					Tags: map[string]string{
						"test3": "testvalue3",
					},
				},
				{
					Tags: map[string]string{
						"": "testvalue4",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when specifying id with tags in a single term", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				ID: "cr-12345749",
				Tags: map[string]string{
					"test": "testvalue",
				},
			}}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when specifying id with ownerID in a single term", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				OwnerID: "012345678901",
				ID:      "cr-12345749",
			}}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when the ownerID is malformed", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				OwnerID: "01234567890", // OwnerID must be 12 digits, this is 11
				Tags: map[string]string{
					"test": "testvalue",
				},
			}}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when the ownerID is set by itself", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				OwnerID: "012345678901",
			}}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should succeed with a valid instanceMatchCriteria 'open'", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				InstanceMatchCriteria: "open",
			}}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed with a valid instanceMatchCriteria 'targeted'", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				InstanceMatchCriteria: "targeted",
			}}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed with instanceMatchCriteria combined with tags", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				InstanceMatchCriteria: "open",
				Tags: map[string]string{
					"test": "testvalue",
				},
			}}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed with instanceMatchCriteria combined with ownerID and tags", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				InstanceMatchCriteria: "targeted",
				OwnerID:               "012345678901",
				Tags: map[string]string{
					"test": "testvalue",
				},
			}}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should fail with invalid instanceMatchCriteria value", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				InstanceMatchCriteria: "invalid",
			}}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when specifying id with instanceMatchCriteria", func() {
			nc.Spec.CapacityReservationSelectorTerms = []v1.CapacityReservationSelectorTerm{{
				ID:                    "cr-12345749",
				InstanceMatchCriteria: "open",
			}}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
	})
	Context("AMISelectorTerms", func() {
		It("should succeed with a valid ami selector on alias", func() {
			nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{
				Alias: "al2023@latest",
			}}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed with a valid ami selector on tags", func() {
			nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{
				{
					Tags: map[string]string{
						"test": "testvalue",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed with a valid ami selector on id", func() {
			nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{
				{
					ID: "ami-12345749",
				},
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed with a valid ami selector on name", func() {
			nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{
				{
					Name: "testname",
				},
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed with a valid ami selector on name and owner", func() {
			nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{
				{
					Name:  "testname",
					Owner: "testowner",
				},
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed when an ami selector term has an owner key with tags", func() {
			nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{
				{
					Owner: "testowner",
					Tags: map[string]string{
						"test": "testvalue",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should fail when a ami selector term has no values", func() {
			nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{
				{},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when a ami selector term has no tag map values", func() {
			nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{
				{
					Tags: map[string]string{},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when a ami selector term has a tag map key that is empty", func() {
			nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{
				{
					Tags: map[string]string{
						"test": "",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when a ami selector term has a tag map value that is empty", func() {
			nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{
				{
					Tags: map[string]string{
						"": "testvalue",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when the last ami selector is invalid", func() {
			nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{
				{
					Tags: map[string]string{
						"test": "testvalue",
					},
				},
				{
					Tags: map[string]string{
						"test2": "testvalue2",
					},
				},
				{
					Tags: map[string]string{
						"test3": "testvalue3",
					},
				},
				{
					Tags: map[string]string{
						"": "testvalue4",
					},
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		DescribeTable(
			"should fail when specifying id with other fields",
			func(mutation v1.AMISelectorTerm) {
				term := v1.AMISelectorTerm{ID: "ami-1234749"}
				Expect(mergo.Merge(&term, &mutation)).To(Succeed())
				nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{term}
				Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
			},
			Entry("alias", v1.AMISelectorTerm{Alias: "al2023@latest"}),
			Entry("tags", v1.AMISelectorTerm{
				Tags: map[string]string{"test": "testvalue"},
			}),
			Entry("name", v1.AMISelectorTerm{Name: "my-custom-ami"}),
			Entry("owner", v1.AMISelectorTerm{Owner: "123456789"}),
		)
		DescribeTable(
			"should fail when specifying alias with other fields",
			func(mutation v1.AMISelectorTerm) {
				term := v1.AMISelectorTerm{Alias: "al2023@latest"}
				Expect(mergo.Merge(&term, &mutation)).To(Succeed())
				nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{term}
				Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
			},
			Entry("id", v1.AMISelectorTerm{ID: "ami-1234749"}),
			Entry("tags", v1.AMISelectorTerm{
				Tags: map[string]string{"test": "testvalue"},
			}),
			Entry("name", v1.AMISelectorTerm{Name: "my-custom-ami"}),
			Entry("owner", v1.AMISelectorTerm{Owner: "123456789"}),
		)
		It("should fail when specifying alias with other terms", func() {
			nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{
				{Alias: "al2023@latest"},
				{ID: "ami-1234749"},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		DescribeTable(
			"should succeed for valid aliases",
			func(alias, family string) {
				nc.Spec.AMIFamily = lo.ToPtr(family)
				nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: alias}}
				Expect(env.Client.Create(ctx, nc)).To(Succeed())
			},
			Entry("al2 (latest)", "al2@latest", v1.AMIFamilyAL2),
			Entry("al2 (pinned)", "al2@v20240625", v1.AMIFamilyAL2),
			Entry("al2023 (latest)", "al2023@latest", v1.AMIFamilyAL2023),
			Entry("al2023 (pinned)", "al2023@v20240625", v1.AMIFamilyAL2023),
			Entry("bottlerocket (latest)", "bottlerocket@latest", v1.AMIFamilyBottlerocket),
			Entry("bottlerocket (pinned)", "bottlerocket@1.10.0", v1.AMIFamilyBottlerocket),
			Entry("windows2019 (latest)", "windows2019@latest", v1.AMIFamilyWindows2019),
			Entry("windows2022 (latest)", "windows2022@latest", v1.AMIFamilyWindows2022),
			Entry("windows2025 (latest)", "windows2025@latest", v1.AMIFamilyWindows2025),
		)
		DescribeTable(
			"should fail for incorrectly formatted aliases",
			func(aliases ...string) {
				for _, alias := range aliases {
					nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: alias}}
					Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
				}
			},
			Entry("missing family", "@latest"),
			Entry("missing version", "al2023", "al2023@"),
			Entry("invalid separator", "al2023-latest"),
		)
		It("should fail for an alias with an invalid family", func() {
			nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: "ubuntu@latest"}}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		DescribeTable(
			"should fail when specifying non-latest versions with Windows aliases",
			func(alias string) {
				nc.Spec.AMISelectorTerms = []v1.AMISelectorTerm{{Alias: alias}}
				Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
			},
			Entry("Windows2019", "windows2019@v1.0.0"),
			Entry("Windows2022", "windows2022@v1.0.0"),
			Entry("Windows2025", "windows2025@v1.0.0"),
		)
	})
	// spec.kubelet is an open map with x-kubernetes-preserve-unknown-fields, so the API server
	// neither knows its fields nor will compile CEL against it. It is validated in the reconcile
	// loop instead -- see TestValidateKubeletConfig in kubeletconfiguration_validation_test.go.
	// The only thing admission enforces is the map's own shape, which is what these cover.
	Context("Kubelet", func() {
		It("should succeed for valid inputs", func() {
			nc.Spec.Kubelet = awstest.MustMakeKubeletConfiguration(v1.ParsedKubeletConfig{
				MaxPods:        lo.ToPtr(intstr.FromInt32(110)),
				PodsPerCore:    lo.ToPtr(int32(10)),
				KubeReserved:   map[string]string{"cpu": "200m", "memory": "100Mi"},
				SystemReserved: map[string]string{"cpu": "200m", "memory": "100Mi"},
				EvictionHard:   map[string]string{"memory.available": "5%"},
			})
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should persist a field Karpenter has no Go representation for", func() {
			// The passthrough guarantee: a field Karpenter knows nothing about survives a
			// round-trip unaltered, which is what lets a user set a kubelet field newer than the
			// one Karpenter was built against.
			nc.Spec.Kubelet = v1.KubeletConfiguration{"serializeImagePulls": v1.JSONValue(false)}
			Expect(env.Client.Create(ctx, nc, client.FieldValidation(metav1.FieldValidationStrict))).To(Succeed())
			persisted := &v1.EC2NodeClass{}
			Expect(env.Client.Get(ctx, client.ObjectKeyFromObject(nc), persisted)).To(Succeed())
			Expect(persisted.Spec.Kubelet).To(HaveKey("serializeImagePulls"))
		})
		It("should admit a configuration the kubelet library rejects", func() {
			// Nothing here is admission's job to catch: the API server has no schema for these
			// fields, and strict validation can't help since an unknown field under a
			// preserve-unknown-fields map isn't unknown to the API server at all. This is the
			// reason validation lives in the controller, so it is asserted rather than assumed --
			// admission accepts it, and ValidateKubeletConfig is what reports it.
			nc.Spec.Kubelet = v1.KubeletConfiguration{
				"notAKubeletField": v1.JSONValue(true),
				"podsPerCore":      v1.JSONValue("ten"),
			}
			Expect(env.Client.Create(ctx, nc, client.FieldValidation(metav1.FieldValidationStrict))).To(Succeed())
			persisted := &v1.EC2NodeClass{}
			Expect(env.Client.Get(ctx, client.ObjectKeyFromObject(nc), persisted)).To(Succeed())
			Expect(persisted.Spec.Kubelet).To(HaveKey("notAKubeletField"))
			Expect(v1.ValidateKubeletConfig(persisted.Spec.Kubelet)).ToNot(BeEmpty())
		})
		It("should preserve a nested subtree unaltered", func() {
			// logging nests three levels deep and mixes a duration string with a quantity, so it
			// is the sharpest check that preserve-unknown-fields doesn't flatten or coerce
			// anything on the way to storage.
			logging := map[string]any{
				"format":         "json",
				"flushFrequency": "5s",
				"options":        map[string]any{"json": map[string]any{"infoBufferSize": "100Mi", "splitStream": true}},
			}
			nc.Spec.Kubelet = v1.KubeletConfiguration{"logging": v1.JSONValue(logging)}
			Expect(env.Client.Create(ctx, nc, client.FieldValidation(metav1.FieldValidationStrict))).To(Succeed())
			persisted := &v1.EC2NodeClass{}
			Expect(env.Client.Get(ctx, client.ObjectKeyFromObject(nc), persisted)).To(Succeed())
			var roundTripped map[string]any
			Expect(json.Unmarshal(persisted.Spec.Kubelet["logging"].Raw, &roundTripped)).To(Succeed())
			Expect(roundTripped).To(Equal(logging))
			Expect(v1.ValidateKubeletConfig(persisted.Spec.Kubelet)).To(BeEmpty())
		})
	})
	Context("MetadataOptions", func() {
		It("should succeed for valid inputs", func() {
			nc.Spec.MetadataOptions = &v1.MetadataOptions{
				HTTPEndpoint:            aws.String("disabled"),
				HTTPProtocolIPv6:        aws.String("enabled"),
				HTTPPutResponseHopLimit: aws.Int64(34),
				HTTPTokens:              aws.String("optional"),
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should fail for invalid for HTTPEndpoint", func() {
			nc.Spec.MetadataOptions = &v1.MetadataOptions{
				HTTPEndpoint: aws.String("test"),
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail for invalid for HTTPProtocolIPv6", func() {
			nc.Spec.MetadataOptions = &v1.MetadataOptions{
				HTTPProtocolIPv6: aws.String("test"),
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail for invalid for HTTPPutResponseHopLimit", func() {
			nc.Spec.MetadataOptions = &v1.MetadataOptions{
				HTTPPutResponseHopLimit: aws.Int64(-5),
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail for invalid for HTTPTokens", func() {
			nc.Spec.MetadataOptions = &v1.MetadataOptions{
				HTTPTokens: aws.String("test"),
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
	})
	Context("BlockDeviceMappings", func() {
		It("should accept a volumeSize quantity", func() {
			nodeClass := &v1.EC2NodeClass{
				ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
				Spec: v1.EC2NodeClassSpec{
					AMISelectorTerms:           nc.Spec.AMISelectorTerms,
					SubnetSelectorTerms:        nc.Spec.SubnetSelectorTerms,
					SecurityGroupSelectorTerms: nc.Spec.SecurityGroupSelectorTerms,
					Role:                       nc.Spec.Role,
					BlockDeviceMappings: []*v1.BlockDeviceMapping{
						{DeviceName: aws.String("/dev/xvda"), EBS: &v1.BlockDevice{VolumeSize: aws.String("20Gi")}},
					},
				},
			}
			Expect(env.Client.Create(ctx, nodeClass)).To(Succeed())
		})
		It("should accept a volumeSize CEL expression", func() {
			nodeClass := &v1.EC2NodeClass{
				ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
				Spec: v1.EC2NodeClassSpec{
					AMISelectorTerms:           nc.Spec.AMISelectorTerms,
					SubnetSelectorTerms:        nc.Spec.SubnetSelectorTerms,
					SecurityGroupSelectorTerms: nc.Spec.SecurityGroupSelectorTerms,
					Role:                       nc.Spec.Role,
					BlockDeviceMappings: []*v1.BlockDeviceMapping{{
						DeviceName: aws.String("/dev/xvda"),
						EBS:        &v1.BlockDevice{VolumeSize: aws.String("vcpus * 10")},
					}},
				},
			}
			Expect(env.Client.Create(ctx, nodeClass)).To(Succeed())
		})
		It("should defer loosely matched volumeSize expressions to controller validation", func() {
			nodeClass := &v1.EC2NodeClass{
				ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
				Spec: v1.EC2NodeClassSpec{
					AMISelectorTerms:           nc.Spec.AMISelectorTerms,
					SubnetSelectorTerms:        nc.Spec.SubnetSelectorTerms,
					SecurityGroupSelectorTerms: nc.Spec.SecurityGroupSelectorTerms,
					Role:                       nc.Spec.Role,
					BlockDeviceMappings: []*v1.BlockDeviceMapping{{
						DeviceName: aws.String("/dev/xvda"),
						EBS:        &v1.BlockDevice{VolumeSize: aws.String("foo vcpus")},
					}},
				},
			}
			Expect(env.Client.Create(ctx, nodeClass)).To(Succeed())
		})
		It("should fail for an invalid volumeSize CEL expression", func() {
			nodeClass := &v1.EC2NodeClass{
				ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
				Spec: v1.EC2NodeClassSpec{
					AMISelectorTerms:           nc.Spec.AMISelectorTerms,
					SubnetSelectorTerms:        nc.Spec.SubnetSelectorTerms,
					SecurityGroupSelectorTerms: nc.Spec.SecurityGroupSelectorTerms,
					Role:                       nc.Spec.Role,
					BlockDeviceMappings: []*v1.BlockDeviceMapping{
						{DeviceName: aws.String("/dev/xvda"), EBS: &v1.BlockDevice{VolumeSize: aws.String("not valid (")}},
					},
				},
			}
			Expect(env.Client.Create(ctx, nodeClass)).ToNot(Succeed())
		})
		It("should fail with a volumeSize over 512 characters", func() {
			nodeClass := &v1.EC2NodeClass{
				ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
				Spec: v1.EC2NodeClassSpec{
					AMISelectorTerms:           nc.Spec.AMISelectorTerms,
					SubnetSelectorTerms:        nc.Spec.SubnetSelectorTerms,
					SecurityGroupSelectorTerms: nc.Spec.SecurityGroupSelectorTerms,
					Role:                       nc.Spec.Role,
					BlockDeviceMappings: []*v1.BlockDeviceMapping{
						{DeviceName: aws.String("/dev/xvda"), EBS: &v1.BlockDevice{VolumeSize: aws.String(strings.Repeat("1", 513))}},
					},
				},
			}
			Expect(env.Client.Create(ctx, nodeClass)).ToNot(Succeed())
		})
		It("should succeed if more than one root volume is specified", func() {
			nodeClass := &v1.EC2NodeClass{
				ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
				Spec: v1.EC2NodeClassSpec{
					AMISelectorTerms:           nc.Spec.AMISelectorTerms,
					SubnetSelectorTerms:        nc.Spec.SubnetSelectorTerms,
					SecurityGroupSelectorTerms: nc.Spec.SecurityGroupSelectorTerms,
					Role:                       nc.Spec.Role,
					BlockDeviceMappings: []*v1.BlockDeviceMapping{
						{
							DeviceName: aws.String("map-device-1"),
							EBS: &v1.BlockDevice{
								VolumeSize: aws.String("500G"),
							},

							RootVolume: true,
						},
						{
							DeviceName: aws.String("map-device-2"),
							EBS: &v1.BlockDevice{
								VolumeSize: aws.String("50T"),
							},

							RootVolume: false,
						},
					},
				},
			}
			Expect(env.Client.Create(ctx, nodeClass)).To(Succeed())
		})
		It("should succeed for valid VolumeSize in G", func() {
			nodeClass := &v1.EC2NodeClass{
				ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
				Spec: v1.EC2NodeClassSpec{
					AMISelectorTerms:           nc.Spec.AMISelectorTerms,
					SubnetSelectorTerms:        nc.Spec.SubnetSelectorTerms,
					SecurityGroupSelectorTerms: nc.Spec.SecurityGroupSelectorTerms,
					Role:                       nc.Spec.Role,
					BlockDeviceMappings: []*v1.BlockDeviceMapping{
						{
							DeviceName: aws.String("map-device-1"),
							EBS: &v1.BlockDevice{
								VolumeSize: aws.String("58G"),
							},
							RootVolume: false,
						},
					},
				},
			}
			Expect(env.Client.Create(ctx, nodeClass)).To(Succeed())
		})
		It("should succeed for valid VolumeSize in T", func() {
			nodeClass := &v1.EC2NodeClass{
				ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
				Spec: v1.EC2NodeClassSpec{
					AMISelectorTerms:           nc.Spec.AMISelectorTerms,
					SubnetSelectorTerms:        nc.Spec.SubnetSelectorTerms,
					SecurityGroupSelectorTerms: nc.Spec.SecurityGroupSelectorTerms,
					Role:                       nc.Spec.Role,
					BlockDeviceMappings: []*v1.BlockDeviceMapping{
						{
							DeviceName: aws.String("map-device-1"),
							EBS: &v1.BlockDevice{
								VolumeSize: aws.String("45T"),
							},
							RootVolume: false,
						},
					},
				},
			}
			Expect(env.Client.Create(ctx, nodeClass)).To(Succeed())
		})
		It("should fail if more than one root volume is specified", func() {
			nodeClass := &v1.EC2NodeClass{
				ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
				Spec: v1.EC2NodeClassSpec{
					AMISelectorTerms:           nc.Spec.AMISelectorTerms,
					SubnetSelectorTerms:        nc.Spec.SubnetSelectorTerms,
					SecurityGroupSelectorTerms: nc.Spec.SecurityGroupSelectorTerms,
					Role:                       nc.Spec.Role,
					BlockDeviceMappings: []*v1.BlockDeviceMapping{
						{
							DeviceName: aws.String("map-device-1"),
							EBS: &v1.BlockDevice{
								VolumeSize: aws.String("50G"),
							},
							RootVolume: true,
						},
						{
							DeviceName: aws.String("map-device-2"),
							EBS: &v1.BlockDevice{
								VolumeSize: aws.String("50G"),
							},
							RootVolume: true,
						},
					},
				},
			}
			Expect(env.Client.Create(ctx, nodeClass)).To(Not(Succeed()))
		})
		It("should fail VolumeSize is less then 1Gi/1G", func() {
			nodeClass := &v1.EC2NodeClass{
				ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
				Spec: v1.EC2NodeClassSpec{
					AMISelectorTerms:           nc.Spec.AMISelectorTerms,
					SubnetSelectorTerms:        nc.Spec.SubnetSelectorTerms,
					SecurityGroupSelectorTerms: nc.Spec.SecurityGroupSelectorTerms,
					Role:                       nc.Spec.Role,
					BlockDeviceMappings: []*v1.BlockDeviceMapping{
						{
							DeviceName: aws.String("map-device-1"),
							EBS: &v1.BlockDevice{
								VolumeSize: aws.String("1m"),
							},
							RootVolume: false,
						},
					},
				},
			}
			Expect(env.Client.Create(ctx, nodeClass)).To(Not(Succeed()))
		})
		It("should fail VolumeSize is greater then 64T", func() {
			nodeClass := &v1.EC2NodeClass{
				ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
				Spec: v1.EC2NodeClassSpec{
					AMISelectorTerms:           nc.Spec.AMISelectorTerms,
					SubnetSelectorTerms:        nc.Spec.SubnetSelectorTerms,
					SecurityGroupSelectorTerms: nc.Spec.SecurityGroupSelectorTerms,
					Role:                       nc.Spec.Role,
					BlockDeviceMappings: []*v1.BlockDeviceMapping{
						{
							DeviceName: aws.String("map-device-1"),
							EBS: &v1.BlockDevice{
								VolumeSize: aws.String("100T"),
							},
							RootVolume: false,
						},
					},
				},
			}
			Expect(env.Client.Create(ctx, nodeClass)).To(Not(Succeed()))
		})
		DescribeTable("should validate VolumeSize against the 64Ti gp3 maximum",
			func(size string, valid bool) {
				nc.Spec.BlockDeviceMappings = []*v1.BlockDeviceMapping{{
					DeviceName: aws.String("map-device-1"),
					EBS:        &v1.BlockDevice{VolumeSize: lo.ToPtr(size)},
				}}
				if valid {
					Expect(env.Client.Create(ctx, nc)).To(Succeed())
				} else {
					Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
				}
			},
			Entry("18Ti", "18Ti", true),
			Entry("59Ti", "59Ti", true),
			Entry("64Ti", "64Ti", true),
			Entry("65535Gi", "65535Gi", true),
			Entry("70368G", "70368G", true),
			Entry("70T", "70T", true),
			Entry("65Ti", "65Ti", false),
			Entry("65537Gi", "65537Gi", false),
			Entry("70369G", "70369G", false),
			Entry("71T", "71T", false),
		)
		DescribeTable("should validate VolumeType",
			func(volumeType string, iops *int64, valid bool) {
				nc.Spec.BlockDeviceMappings = []*v1.BlockDeviceMapping{{
					DeviceName: aws.String("map-device-1"),
					EBS: &v1.BlockDevice{
						VolumeSize: aws.String("500Gi"),
						VolumeType: aws.String(volumeType),
						IOPS:       iops,
					},
				}}
				if valid {
					Expect(env.Client.Create(ctx, nc)).To(Succeed())
				} else {
					Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
				}
			},
			Entry("standard", "standard", nil, true),
			Entry("gp2", "gp2", nil, true),
			Entry("gp3", "gp3", nil, true),
			Entry("gp3a", "gp3a", nil, true),
			Entry("io1 with iops", "io1", aws.Int64(3000), true),
			Entry("io2 with iops", "io2", aws.Int64(3000), true),
			Entry("io2a with iops", "io2a", aws.Int64(3000), true),
			Entry("io1 without iops", "io1", nil, false),
			Entry("io2 without iops", "io2", nil, false),
			Entry("io2a without iops", "io2a", nil, false),
			Entry("st1", "st1", nil, true),
			Entry("sc1", "sc1", nil, true),
			Entry("gp4", "gp4", nil, false),
		)
		It("should fail for VolumeSize that do not parse into quantity values", func() {
			nodeClass := &v1.EC2NodeClass{
				ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
				Spec: v1.EC2NodeClassSpec{
					AMISelectorTerms:           nc.Spec.AMISelectorTerms,
					SubnetSelectorTerms:        nc.Spec.SubnetSelectorTerms,
					SecurityGroupSelectorTerms: nc.Spec.SecurityGroupSelectorTerms,
					Role:                       nc.Spec.Role,
					BlockDeviceMappings: []*v1.BlockDeviceMapping{
						{
							DeviceName: aws.String("map-device-1"),
							EBS: &v1.BlockDevice{
								VolumeSize: aws.String("invalid"),
							},
							RootVolume: false,
						},
					},
				},
			}
			Expect(env.Client.Create(ctx, nodeClass)).To(Not(Succeed()))
		})
		It("should fail if VolumeInitializationRate set but SnapshotID not specified", func() {
			nodeClass := &v1.EC2NodeClass{
				ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
				Spec: v1.EC2NodeClassSpec{
					AMISelectorTerms:           nc.Spec.AMISelectorTerms,
					SubnetSelectorTerms:        nc.Spec.SubnetSelectorTerms,
					SecurityGroupSelectorTerms: nc.Spec.SecurityGroupSelectorTerms,
					Role:                       nc.Spec.Role,
					BlockDeviceMappings: []*v1.BlockDeviceMapping{
						{
							DeviceName: aws.String("map-device-1"),
							EBS: &v1.BlockDevice{
								VolumeSize:               aws.String("invalid"),
								VolumeInitializationRate: aws.Int32(100),
							},
							RootVolume: false,
						},
					},
				},
			}
			Expect(env.Client.Create(ctx, nodeClass)).To(Not(Succeed()))
		})
		It("should fail if VolumeInitializationRate too low", func() {
			nodeClass := &v1.EC2NodeClass{
				ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
				Spec: v1.EC2NodeClassSpec{
					AMISelectorTerms:           nc.Spec.AMISelectorTerms,
					SubnetSelectorTerms:        nc.Spec.SubnetSelectorTerms,
					SecurityGroupSelectorTerms: nc.Spec.SecurityGroupSelectorTerms,
					Role:                       nc.Spec.Role,
					BlockDeviceMappings: []*v1.BlockDeviceMapping{
						{
							DeviceName: aws.String("map-device-1"),
							EBS: &v1.BlockDevice{
								VolumeSize:               aws.String("invalid"),
								SnapshotID:               aws.String("snap-1"),
								VolumeInitializationRate: aws.Int32(99),
							},
							RootVolume: false,
						},
					},
				},
			}
			Expect(env.Client.Create(ctx, nodeClass)).To(Not(Succeed()))
		})
		It("should fail if VolumeInitializationRate too high", func() {
			nodeClass := &v1.EC2NodeClass{
				ObjectMeta: test.ObjectMeta(metav1.ObjectMeta{}),
				Spec: v1.EC2NodeClassSpec{
					AMISelectorTerms:           nc.Spec.AMISelectorTerms,
					SubnetSelectorTerms:        nc.Spec.SubnetSelectorTerms,
					SecurityGroupSelectorTerms: nc.Spec.SecurityGroupSelectorTerms,
					Role:                       nc.Spec.Role,
					BlockDeviceMappings: []*v1.BlockDeviceMapping{
						{
							DeviceName: aws.String("map-device-1"),
							EBS: &v1.BlockDevice{
								VolumeSize:               aws.String("invalid"),
								SnapshotID:               aws.String("snap-1"),
								VolumeInitializationRate: aws.Int32(888),
							},
							RootVolume: false,
						},
					},
				},
			}
			Expect(env.Client.Create(ctx, nodeClass)).To(Not(Succeed()))
		})
	})
	Context("NetworkInterfaces", func() {
		It("should succeed with valid multiple network interfaces", func() {
			nc.Spec.NetworkInterfaces = []*v1.NetworkInterface{
				{
					NetworkCardIndex: 0,
					DeviceIndex:      0,
					InterfaceType:    v1.InterfaceTypeInterface,
				},
				{
					NetworkCardIndex: 0,
					DeviceIndex:      1,
					InterfaceType:    v1.InterfaceTypeEFAOnly,
				},
				{
					NetworkCardIndex: 1,
					DeviceIndex:      0,
					InterfaceType:    v1.InterfaceTypeEFAOnly,
				},
				{
					NetworkCardIndex: 1,
					DeviceIndex:      1,
					InterfaceType:    v1.InterfaceTypeInterface,
				},
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed when network interfaces is empty", func() {
			nc.Spec.NetworkInterfaces = []*v1.NetworkInterface{}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should fail with an invalid interface type", func() {
			nc.Spec.NetworkInterfaces = []*v1.NetworkInterface{
				{
					NetworkCardIndex: 0,
					DeviceIndex:      0,
					InterfaceType:    "efa",
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail with a negative NetworkCardIndex", func() {
			nc.Spec.NetworkInterfaces = []*v1.NetworkInterface{
				{
					NetworkCardIndex: 0,
					DeviceIndex:      0,
					InterfaceType:    v1.InterfaceTypeInterface,
				},
				{
					NetworkCardIndex: -1,
					DeviceIndex:      0,
					InterfaceType:    v1.InterfaceTypeInterface,
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail with a negative DeviceIndex", func() {
			nc.Spec.NetworkInterfaces = []*v1.NetworkInterface{
				{
					NetworkCardIndex: -1,
					DeviceIndex:      0,
					InterfaceType:    v1.InterfaceTypeInterface,
				},
				{
					NetworkCardIndex: 0,
					DeviceIndex:      -1,
					InterfaceType:    v1.InterfaceTypeInterface,
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail with duplicate Network Interface and Device Index fields", func() {
			nc.Spec.NetworkInterfaces = []*v1.NetworkInterface{
				{
					NetworkCardIndex: 0,
					DeviceIndex:      0,
					InterfaceType:    v1.InterfaceTypeInterface,
				},
				{
					NetworkCardIndex: 0,
					DeviceIndex:      1,
					InterfaceType:    v1.InterfaceTypeEFAOnly,
				},
				{
					NetworkCardIndex: 1,
					DeviceIndex:      0,
					InterfaceType:    v1.InterfaceTypeInterface,
				},
				{
					NetworkCardIndex: 1,
					DeviceIndex:      0,
					InterfaceType:    v1.InterfaceTypeEFAOnly,
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail with no primary network interface", func() {
			nc.Spec.NetworkInterfaces = []*v1.NetworkInterface{
				{
					NetworkCardIndex: 0,
					DeviceIndex:      1,
					InterfaceType:    v1.InterfaceTypeInterface,
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when primary network interface is not ENA", func() {
			nc.Spec.NetworkInterfaces = []*v1.NetworkInterface{
				{
					NetworkCardIndex: 0,
					DeviceIndex:      0,
					InterfaceType:    v1.InterfaceTypeEFAOnly,
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when multiple EFA devices on one network card", func() {
			nc.Spec.NetworkInterfaces = []*v1.NetworkInterface{
				{
					NetworkCardIndex: 0,
					DeviceIndex:      0,
					InterfaceType:    v1.InterfaceTypeInterface,
				},
				{
					NetworkCardIndex: 1,
					DeviceIndex:      0,
					InterfaceType:    v1.InterfaceTypeEFAOnly,
				},
				{
					NetworkCardIndex: 1,
					DeviceIndex:      1,
					InterfaceType:    v1.InterfaceTypeEFAOnly,
				},
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
	})
	Context("ConnectionTracking", func() {
		It("should fail when connectionTracking is specified with no fields set", func() {
			nc.Spec.ConnectionTracking = &v1.ConnectionTracking{}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should succeed with valid tcpEstablishedTimeout", func() {
			nc.Spec.ConnectionTracking = &v1.ConnectionTracking{
				TCPEstablishedTimeout: lo.ToPtr(int32(60)),
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed with valid udpStreamTimeout", func() {
			nc.Spec.ConnectionTracking = &v1.ConnectionTracking{
				UDPStreamTimeout: lo.ToPtr(int32(120)),
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed with valid udpTimeout", func() {
			nc.Spec.ConnectionTracking = &v1.ConnectionTracking{
				UDPTimeout: lo.ToPtr(int32(45)),
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed with all valid connection tracking settings", func() {
			nc.Spec.ConnectionTracking = &v1.ConnectionTracking{
				TCPEstablishedTimeout: lo.ToPtr(int32(432000)), // 5 days
				UDPStreamTimeout:      lo.ToPtr(int32(180)),
				UDPTimeout:            lo.ToPtr(int32(60)),
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should fail when tcpEstablishedTimeout is below minimum (60s)", func() {
			nc.Spec.ConnectionTracking = &v1.ConnectionTracking{
				TCPEstablishedTimeout: lo.ToPtr(int32(59)),
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when tcpEstablishedTimeout is above maximum (432000s)", func() {
			nc.Spec.ConnectionTracking = &v1.ConnectionTracking{
				TCPEstablishedTimeout: lo.ToPtr(int32(432001)),
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when udpStreamTimeout is below minimum (60s)", func() {
			nc.Spec.ConnectionTracking = &v1.ConnectionTracking{
				UDPStreamTimeout: lo.ToPtr(int32(59)),
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when udpStreamTimeout is above maximum (180s)", func() {
			nc.Spec.ConnectionTracking = &v1.ConnectionTracking{
				UDPStreamTimeout: lo.ToPtr(int32(181)),
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when udpTimeout is below minimum (30s)", func() {
			nc.Spec.ConnectionTracking = &v1.ConnectionTracking{
				UDPTimeout: lo.ToPtr(int32(29)),
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should fail when udpTimeout is above maximum (60s)", func() {
			nc.Spec.ConnectionTracking = &v1.ConnectionTracking{
				UDPTimeout: lo.ToPtr(int32(61)),
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
	})
	Context("Role Immutability", func() {
		It("should fail if role is not defined", func() {
			nc.Spec.Role = ""
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should succeed when updating the role", func() {
			nc.Spec.Role = "test-role"
			Expect(env.Client.Create(ctx, nc)).To(Succeed())

			nc.Spec.Role = "test-role2"
			Expect(env.Client.Update(ctx, nc)).To(Succeed())
		})
		It("should succeed to switch between an unmanaged and managed instance profile", func() {
			nc.Spec.Role = ""
			nc.Spec.InstanceProfile = lo.ToPtr("test-instance-profile")
			Expect(env.Client.Create(ctx, nc)).To(Succeed())

			nc.Spec.Role = "test-role"
			nc.Spec.InstanceProfile = nil
			Expect(env.Client.Update(ctx, nc)).To(Succeed())
		})
		It("should succeed to switch between a managed and unmanaged instance profile", func() {
			nc.Spec.Role = "test-role"
			nc.Spec.InstanceProfile = nil
			Expect(env.Client.Create(ctx, nc)).To(Succeed())

			nc.Spec.Role = ""
			nc.Spec.InstanceProfile = lo.ToPtr("test-instance-profile")
			Expect(env.Client.Update(ctx, nc)).To(Succeed())
		})
	})

	Context("CPUOptions", func() {
		It("should succeed with nestedVirtualization enabled", func() {
			nc.Spec.CPUOptions = &v1.CPUOptions{
				NestedVirtualization: aws.String("enabled"),
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should succeed with nestedVirtualization disabled", func() {
			nc.Spec.CPUOptions = &v1.CPUOptions{
				NestedVirtualization: aws.String("disabled"),
			}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
		It("should fail with invalid nestedVirtualization value", func() {
			nc.Spec.CPUOptions = &v1.CPUOptions{
				NestedVirtualization: aws.String("invalid"),
			}
			Expect(env.Client.Create(ctx, nc)).ToNot(Succeed())
		})
		It("should succeed with empty CPUOptions", func() {
			nc.Spec.CPUOptions = &v1.CPUOptions{}
			Expect(env.Client.Create(ctx, nc)).To(Succeed())
		})
	})
})
