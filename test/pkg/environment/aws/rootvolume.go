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

package aws

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/smithy-go"
	"github.com/samber/lo"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// GetPreviousPatchAMI returns two AMIs of the same family and Kubernetes minor: target, the patch a node should move
// to, and previous, the patch released before it. They come from the versioned SSM parameters, which for AL2023 are
// /aws/service/eks/optimized-ami/<k8s>/amazon-linux-2023/x86_64/standard/amazon-eks-node-al2023-x86_64-standard-<k8s>-v<YYYYMMDD>/image_id.
//
// target is the recommended AMI. previous is the newest versioned AMI older than the recommended one: the versions are
// sorted by their v<YYYYMMDD> suffix, the recommended AMI is found among them by image ID, and the next older version
// with a different image ID is taken. If the recommended AMI isn't listed as a version yet, the newest version is the
// target and the next older one is previous.
func (env *Environment) GetPreviousPatchAMI(amiFamily string) (previous, target string) {
	GinkgoHelper()
	var ssmPath string
	switch amiFamily {
	case "al2023":
		ssmPath = fmt.Sprintf("/aws/service/eks/optimized-ami/%s/amazon-linux-2023/x86_64/standard", env.K8sVersion())
	default:
		Fail(fmt.Sprintf("GetPreviousPatchAMI doesn't support AMI family %q", amiFamily))
	}
	type version struct{ name, imageID string }
	var versions []version
	recommended := ""
	paginator := ssm.NewGetParametersByPathPaginator(env.SSMAPI, &ssm.GetParametersByPathInput{
		Path:      aws.String(ssmPath),
		Recursive: aws.Bool(true),
	})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(env.Context)
		Expect(err).ToNot(HaveOccurred())
		for _, param := range page.Parameters {
			name := aws.ToString(param.Name)
			if !strings.HasSuffix(name, "/image_id") {
				continue
			}
			parent := strings.TrimSuffix(name, "/image_id")
			last := parent[strings.LastIndex(parent, "/")+1:]
			switch {
			case last == "recommended":
				recommended = aws.ToString(param.Value)
			case strings.Contains(last, "-v"):
				versions = append(versions, version{name: last[strings.LastIndex(last, "-")+1:], imageID: aws.ToString(param.Value)})
			}
		}
	}
	Expect(len(versions)).To(BeNumerically(">=", 2), "need at least two AMI versions under SSM path %s", ssmPath)
	// v<YYYYMMDD> sorts lexically by release date, newest first
	sort.SliceStable(versions, func(i, j int) bool { return versions[i].name > versions[j].name })
	start := lo.IndexOf(lo.Map(versions, func(v version, _ int) string { return v.imageID }), recommended)
	if start < 0 {
		start = 0
	}
	target = versions[start].imageID
	older, ok := lo.Find(versions[start+1:], func(v version) bool { return v.imageID != target })
	Expect(ok).To(BeTrue(), "no AMI version older than %s (%s) under SSM path %s", versions[start].name, target, ssmPath)
	By(fmt.Sprintf("using AMI %s (%s) as the previous patch and %s (%s) as the target", older.imageID, older.name, target, versions[start].name))
	return older.imageID, target
}

// GetMarketplaceAMI returns the newest available x86_64 AWS Marketplace image based on Amazon Linux 2023, which carries
// Marketplace product codes. Callers mustn't launch it: the test account isn't subscribed.
func (env *Environment) GetMarketplaceAMI() string {
	GinkgoHelper()
	var images []ec2types.Image
	paginator := ec2.NewDescribeImagesPaginator(env.EC2API, &ec2.DescribeImagesInput{
		Owners: []string{"aws-marketplace"},
		Filters: []ec2types.Filter{
			{Name: aws.String("architecture"), Values: []string{string(ec2types.ArchitectureValuesX8664)}},
			{Name: aws.String("state"), Values: []string{string(ec2types.ImageStateAvailable)}},
			{Name: aws.String("name"), Values: []string{"*Amazon Linux 2023*"}},
			{Name: aws.String("product-code.type"), Values: []string{string(ec2types.ProductCodeValuesMarketplace)}},
		},
	})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(env.Context)
		Expect(err).ToNot(HaveOccurred())
		images = append(images, lo.Filter(page.Images, func(i ec2types.Image, _ int) bool { return len(i.ProductCodes) > 0 })...)
	}
	Expect(images).ToNot(BeEmpty(), "no Amazon Linux 2023 Marketplace AMI in %s", env.Region)
	// CreationDate is ISO 8601, so it sorts lexically
	image := lo.MaxBy(images, func(a, b ec2types.Image) bool { return aws.ToString(a.CreationDate) > aws.ToString(b.CreationDate) })
	By(fmt.Sprintf("using Marketplace AMI %s (%s)", aws.ToString(image.ImageId), strings.TrimSpace(aws.ToString(image.Name))))
	return aws.ToString(image.ImageId)
}

// ExpectLegacyBIOSCopy registers a copy of the AMI that requires legacy-bios and returns its ID. It keeps the AMI's
// architecture, root device, ENA, SR-IOV, IMDS support and block device mappings. EC2 registers only from snapshots the
// account owns, so each EBS snapshot is copied first. Cleanup deregisters the copy and deletes the copied snapshots.
func (env *Environment) ExpectLegacyBIOSCopy(amiID string) string {
	GinkgoHelper()
	out, err := env.EC2API.DescribeImages(env.Context, &ec2.DescribeImagesInput{ImageIds: []string{amiID}})
	Expect(err).ToNot(HaveOccurred())
	Expect(out.Images).To(HaveLen(1))
	image := out.Images[0]
	tags := []ec2types.Tag{{Key: aws.String("testing/cluster"), Value: aws.String(env.ClusterName)}}
	var copyID string
	var snapshotIDs []string
	DeferCleanup(func() {
		if copyID != "" {
			_, err := env.EC2API.DeregisterImage(env.Context, &ec2.DeregisterImageInput{ImageId: aws.String(copyID)})
			Expect(err).ToNot(HaveOccurred())
		}
		for _, id := range snapshotIDs {
			// The snapshot stays in use by the image briefly after it is deregistered
			Eventually(func(g Gomega) {
				_, err := env.EC2API.DeleteSnapshot(env.Context, &ec2.DeleteSnapshotInput{SnapshotId: aws.String(id)})
				g.Expect(err).ToNot(HaveOccurred())
			}).WithTimeout(time.Minute).Should(Succeed())
		}
	})
	bdms := lo.Map(image.BlockDeviceMappings, func(bdm ec2types.BlockDeviceMapping, _ int) ec2types.BlockDeviceMapping {
		if bdm.Ebs == nil || bdm.Ebs.SnapshotId == nil {
			return bdm
		}
		snapshot, err := env.EC2API.CopySnapshot(env.Context, &ec2.CopySnapshotInput{
			SourceRegion:      aws.String(env.Region),
			SourceSnapshotId:  bdm.Ebs.SnapshotId,
			Description:       aws.String(fmt.Sprintf("legacy-bios copy of %s from %s", aws.ToString(bdm.Ebs.SnapshotId), amiID)),
			TagSpecifications: []ec2types.TagSpecification{{ResourceType: ec2types.ResourceTypeSnapshot, Tags: tags}},
		})
		Expect(err).ToNot(HaveOccurred())
		snapshotIDs = append(snapshotIDs, aws.ToString(snapshot.SnapshotId))
		ebs := *bdm.Ebs
		// The copied snapshot sets the encryption
		ebs.SnapshotId, ebs.Encrypted, ebs.KmsKeyId = snapshot.SnapshotId, nil, nil
		bdm.Ebs = &ebs
		return bdm
	})
	Expect(ec2.NewSnapshotCompletedWaiter(env.EC2API).Wait(env.Context, &ec2.DescribeSnapshotsInput{SnapshotIds: snapshotIDs}, 10*time.Minute)).To(Succeed())
	registered, err := env.EC2API.RegisterImage(env.Context, &ec2.RegisterImageInput{
		Name:                aws.String(fmt.Sprintf("%s-legacy-bios-%s", aws.ToString(image.Name), lo.RandomString(8, lo.LowerCaseLettersCharset))),
		Description:         aws.String(fmt.Sprintf("legacy-bios copy of %s", amiID)),
		BootMode:            ec2types.BootModeValuesLegacyBios,
		Architecture:        image.Architecture,
		RootDeviceName:      image.RootDeviceName,
		VirtualizationType:  aws.String(string(image.VirtualizationType)),
		EnaSupport:          image.EnaSupport,
		SriovNetSupport:     image.SriovNetSupport,
		ImdsSupport:         image.ImdsSupport,
		BlockDeviceMappings: bdms,
		TagSpecifications:   []ec2types.TagSpecification{{ResourceType: ec2types.ResourceTypeImage, Tags: tags}},
	})
	Expect(err).ToNot(HaveOccurred())
	copyID = aws.ToString(registered.ImageId)
	Expect(ec2.NewImageAvailableWaiter(env.EC2API).Wait(env.Context, &ec2.DescribeImagesInput{ImageIds: []string{copyID}}, 10*time.Minute)).To(Succeed())
	By(fmt.Sprintf("registered %s, a legacy-bios copy of %s", copyID, amiID))
	return copyID
}

// GetReplaceRootVolumeTasks returns every replace root volume task EC2 lists for the instances, by anyone, in any state.
func (env *Environment) GetReplaceRootVolumeTasks(instanceIDs ...string) []ec2types.ReplaceRootVolumeTask {
	GinkgoHelper()
	if len(instanceIDs) == 0 {
		return nil
	}
	var tasks []ec2types.ReplaceRootVolumeTask
	for _, chunk := range lo.Chunk(lo.Uniq(instanceIDs), 200) {
		paginator := ec2.NewDescribeReplaceRootVolumeTasksPaginator(env.EC2API, &ec2.DescribeReplaceRootVolumeTasksInput{
			Filters: []ec2types.Filter{{Name: aws.String("instance-id"), Values: chunk}},
		})
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(env.Context)
			Expect(err).ToNot(HaveOccurred())
			tasks = append(tasks, page.ReplaceRootVolumeTasks...)
		}
	}
	return tasks
}

// GetVolumeIfExists returns the volume, or false once EC2 no longer finds it or reports it deleted.
func (env *Environment) GetVolumeIfExists(id string) (ec2types.Volume, bool) {
	GinkgoHelper()
	out, err := env.EC2API.DescribeVolumes(env.Context, &ec2.DescribeVolumesInput{VolumeIds: []string{id}})
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok && apiErr.ErrorCode() == "InvalidVolume.NotFound" {
		return ec2types.Volume{}, false
	}
	Expect(err).ToNot(HaveOccurred())
	if len(out.Volumes) == 0 || out.Volumes[0].State == ec2types.VolumeStateDeleted {
		return ec2types.Volume{}, false
	}
	return out.Volumes[0], true
}

// RootVolumeID returns the ID of the EBS volume attached at the instance's root device.
func RootVolumeID(instance ec2types.Instance) string {
	GinkgoHelper()
	bdm, ok := RootBlockDeviceMapping(instance)
	Expect(ok).To(BeTrue(), "instance %s has no EBS volume at its root device %s", aws.ToString(instance.InstanceId), aws.ToString(instance.RootDeviceName))
	return aws.ToString(bdm.Ebs.VolumeId)
}

// RootBlockDeviceMapping returns the instance's block device mapping for its root device.
func RootBlockDeviceMapping(instance ec2types.Instance) (ec2types.InstanceBlockDeviceMapping, bool) {
	return lo.Find(instance.BlockDeviceMappings, func(bdm ec2types.InstanceBlockDeviceMapping) bool {
		return aws.ToString(bdm.DeviceName) == aws.ToString(instance.RootDeviceName) && bdm.Ebs != nil
	})
}
