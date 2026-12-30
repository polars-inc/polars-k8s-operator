// Command immutable-spec adds rules to the PolarsNanookCluster CRD that lock every
// spec field after creation, except the editable ones below.
package main

import (
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

var editable = []string{
	"scheduler.services",
	"workerPool.extras",
	"workerPool.heartBeatInterval",
	"workerPool.maxReplicas",
	"workerPool.outOfCore",
	"workerPool.podTemplate",
	"workerPool.serviceAccount",
	"workerPool.temporaryData",
	"workerPool.workersToKeep",
	// Limited by the rules on WorkerPoolDeclaration.
	"workerPool.minReplicas",
	"workerPool.replicas",
}

func main() {
	path := os.Args[1]
	raw, err := os.ReadFile(path)
	if err != nil {
		log.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(raw, &crd); err != nil {
		log.Fatal(err)
	}
	for _, version := range crd.Spec.Versions {
		schema := version.Schema.OpenAPIV3Schema.Properties
		spec := schema["spec"]
		lock(&spec)
		schema["spec"] = spec
	}
	// Without the status, which controller-gen leaves out too.
	out, err := yaml.Marshal(map[string]any{
		"apiVersion": crd.APIVersion, "kind": crd.Kind, "metadata": crd.ObjectMeta, "spec": crd.Spec,
	})
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(path, append([]byte("---\n"), out...), 0o644); err != nil {
		log.Fatal(err)
	}
}

func lock(spec *apiextensionsv1.JSONSchemaProps) {
	for _, name := range slices.Sorted(maps.Keys(spec.Properties)) {
		if name != "scheduler" && name != "workerPool" {
			addRule(spec, name)
			continue
		}
		for _, field := range slices.Sorted(maps.Keys(spec.Properties[name].Properties)) {
			if path := name + "." + field; !slices.Contains(editable, path) {
				addRule(spec, path)
			}
		}
	}
}

func addRule(spec *apiextensionsv1.JSONSchemaProps, path string) {
	isSet := "has(self." + path + ")"
	if parent, _, nested := strings.Cut(path, "."); nested {
		isSet = "has(self." + parent + ") && " + isSet
	}
	wasSet := strings.ReplaceAll(isSet, "self.", "oldSelf.")
	spec.XValidations = append(spec.XValidations, apiextensionsv1.ValidationRule{
		FieldPath: "." + path,
		Message:   "can't be changed after creation; recreate the cluster to change it",
		// The shorter self.?field == oldSelf.?field exceeds the CEL cost limit.
		Rule: fmt.Sprintf("%[1]s ? %[2]s && self.%[3]s == oldSelf.%[3]s : !(%[2]s)", isSet, wasSet, path),
	})
}
