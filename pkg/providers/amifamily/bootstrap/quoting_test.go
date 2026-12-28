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

package bootstrap

import (
	"context"
	"encoding/base64"
	"io"
	"os/exec"
	"strings"

	"github.com/samber/lo"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
)

var _ = Describe("Quoting", func() {
	optionsWith := func(value string) Options {
		return Options{
			ClusterName:     "name" + value,
			ClusterEndpoint: "https://endpoint" + value,
			CABundle:        lo.ToPtr("ca" + value),
			Labels:          map[string]string{"label": "label" + value},
			KubeletConfig:   &v1.ParsedKubeletConfig{ClusterDNS: []string{"10.0.0.10" + value}},
		}
	}

	Describe("EKS", func() {
		It("should not change how ordinary values are rendered", func() {
			Expect(EKS{Options: optionsWith("")}.eksBootstrapScript()).To(Equal(`#!/bin/bash -xe
exec > >(tee /var/log/user-data.log|logger -t user-data -s 2>/dev/console) 2>&1
/etc/eks/bootstrap.sh 'name' --apiserver-endpoint 'https://endpoint' --b64-cluster-ca 'ca' \
--dns-cluster-ip '10.0.0.10' \
--kubelet-extra-args '--node-labels="label=label" --register-with-taints=""'`))
		})
		// Runs the rendered command with bootstrap.sh replaced by a function that prints its arguments
		DescribeTable("should pass each value to bootstrap.sh as one unchanged argument",
			func(value string) {
				options := optionsWith(value)
				_, arguments, ok := strings.Cut(EKS{Options: options}.eksBootstrapScript(), "/etc/eks/bootstrap.sh ")
				Expect(ok).To(BeTrue())
				//nolint:gosec
				out, err := exec.Command("bash", "-c", `bootstrap() { printf '%s\0' "$@"; }; bootstrap `+arguments).Output()
				Expect(err).ToNot(HaveOccurred())
				Expect(strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")).To(Equal([]string{
					options.ClusterName,
					"--apiserver-endpoint", options.ClusterEndpoint,
					"--b64-cluster-ca", *options.CABundle,
					"--ip-family", "ipv6", // the clusterDNS value isn't a valid IPv4 address
					"--dns-cluster-ip", options.KubeletConfig.ClusterDNS[0],
					"--kubelet-extra-args", strings.Join(options.kubeletExtraArgs(), " "),
				}))
			},
			Entry("single quote", "it's"),
			Entry("only quotes", "'''"),
			Entry("whitespace", "' a  b '"),
			Entry("other special characters", "'$x `y \"z\""),
			Entry("backslash", `\'\`),
			Entry("newline", "a'\nb"),
		)
	})

	DescribeTable("should quote values for PowerShell on Windows",
		func(value, quoted string) {
			encoded, err := Windows{Options: optionsWith(value)}.Script(context.Background())
			Expect(err).ToNot(HaveOccurred())
			script, err := base64.StdEncoding.DecodeString(encoded)
			Expect(err).ToNot(HaveOccurred())
			Expect(string(script)).To(Equal("<powershell>\n" +
				`[string]$EKSBootstrapScriptFile = "$env:ProgramFiles\Amazon\EKS\Start-EKSBootstrap.ps1"` + "\n" +
				"& $EKSBootstrapScriptFile -EKSClusterName 'name" + quoted + "' -APIServerEndpoint 'https://endpoint" + quoted + "'" +
				" -Base64ClusterCA 'ca" + quoted + "' -KubeletExtraArgs '--node-labels=\"label=label" + quoted + "\" --register-with-taints=\"\"'" +
				" -DNSClusterIP '10.0.0.10" + quoted + "'\n</powershell>"))
		},
		Entry("ordinary value", "", ""),
		Entry("single quote", "it's", "it''s"),
		// PowerShell treats these the same as an ASCII single quote
		Entry("typographic quotes", "\u2018a\u2019b\u201ac\u201b", "\u2018\u2018a\u2019\u2019b\u201a\u201ac\u201b\u201b"),
		Entry("characters that aren't special in single quotes", "$x `n", "$x `n"),
	)

	Describe("Validated clusterDNS", func() {
		validate := func(value string) []error {
			return v1.ValidateKubeletConfig(v1.KubeletConfiguration{"clusterDNS": v1.JSONValue([]string{value})})
		}

		It("should render every accepted character unchanged within a single script", func() {
			var accepted strings.Builder
			for r := rune(0); r <= 0xffff; r++ {
				if len(validate(string(r))) == 0 {
					accepted.WriteRune(r)
				}
			}
			value := accepted.String()
			Expect(value).To(Equal(" %,-.0123456789:ABCDEFGHIJKLMNOPQRSTUVWXYZ_abcdefghijklmnopqrstuvwxyz"))
			options := Options{KubeletConfig: &v1.ParsedKubeletConfig{ClusterDNS: []string{value}}}

			encoded, err := EKS{Options: options}.Script(context.Background())
			Expect(err).ToNot(HaveOccurred())
			userData, err := base64.StdEncoding.DecodeString(encoded)
			Expect(err).ToNot(HaveOccurred())
			reader, err := getMultiPartReader(string(userData))
			Expect(err).ToNot(HaveOccurred())
			part, err := reader.NextPart()
			Expect(err).ToNot(HaveOccurred())
			script, err := io.ReadAll(part)
			Expect(err).ToNot(HaveOccurred())
			Expect(string(script)).To(Equal(EKS{Options: options}.eksBootstrapScript()))
			Expect(string(script)).To(ContainSubstring("--dns-cluster-ip '" + value + "'"))
			_, err = reader.NextPart()
			Expect(err).To(MatchError(io.EOF))

			encoded, err = Windows{Options: options}.Script(context.Background())
			Expect(err).ToNot(HaveOccurred())
			userData, err = base64.StdEncoding.DecodeString(encoded)
			Expect(err).ToNot(HaveOccurred())
			Expect(string(userData)).To(HaveSuffix("-DNSClusterIP '" + value + "'\n</powershell>"))
			Expect(strings.Count(string(userData), "<")).To(Equal(2))
		})
	})
})
