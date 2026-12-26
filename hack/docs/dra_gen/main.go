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

package main

import (
	"cmp"
	"fmt"
	"log"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/karpenter-provider-aws/pkg/providers/drametadata"
)

const (
	start = "[comment]: <> (the content below is generated from hack/docs/dra_gen/main.go)"
	end   = "[comment]: <> (end docs generated content from hack/docs/dra_gen/main.go)"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatalf("Usage: %s path/to/markdown.md", os.Args[0])
	}
	path := os.Args[1]
	data, err := os.ReadFile(path)
	if err != nil {
		log.Fatal(err)
	}
	doc := string(data)
	before, rest, _ := strings.Cut(doc, start)
	_, after, ok := strings.Cut(rest, end)
	if !ok || strings.Count(doc, start) != 1 || strings.Count(doc, end) != 1 {
		log.Fatalf("expected one DRA instance table marker pair in %s", path)
	}

	var table strings.Builder
	table.WriteString("| Instance type | GPU | GPUs | EFA devices |\n")
	table.WriteString("|---------------|-----|------|-------------|\n")
	names := slices.SortedFunc(maps.Keys(drametadata.GPUMetadataByInstanceType), compareInstanceTypes)
	for _, name := range names {
		gpu := drametadata.GPUMetadataByInstanceType[name]
		if len(gpu.Devices) == 0 || gpu.Devices[0].Attributes["productName"].StringValue == nil {
			log.Fatalf("missing GPU product name for %s", name)
		}
		product := *gpu.Devices[0].Attributes["productName"].StringValue
		efa := "-"
		if metadata := drametadata.EFAMetadataByInstanceType[name]; metadata != nil {
			efa = strconv.Itoa(metadata.Count)
		}
		fmt.Fprintf(&table, "| `%s` | %s | %d | %s |\n", name, product, gpu.Count, efa)
	}
	output := before + start + "\n\n" + table.String() + "\n" + end + after
	if err := os.WriteFile(path, []byte(output), 0644); err != nil {
		log.Fatal(err)
	}
}

// Group by family and sort sizes numerically (xlarge, 2xlarge, ..., metal).
func compareInstanceTypes(a, b string) int {
	familyA, sizeA, _ := strings.Cut(a, ".")
	familyB, sizeB, _ := strings.Cut(b, ".")
	return cmp.Or(strings.Compare(familyA, familyB), cmp.Compare(sizeRank(sizeA), sizeRank(sizeB)), strings.Compare(a, b))
}

func sizeRank(size string) int {
	switch size {
	case "large":
		return 0
	case "xlarge":
		return 1
	}
	if n, err := strconv.Atoi(strings.TrimSuffix(size, "xlarge")); err == nil {
		return n
	}
	return math.MaxInt
}
