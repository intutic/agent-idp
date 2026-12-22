package v1beta1

import (
	"encoding/json"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1beta1 "github.com/intutic/agent-idp/api/v1beta1"
)

// The CRDs store 1e1.5 as a quantity, and Go does not decode it: one such object would stop the
// operator from seeing its kind in the whole cluster.
var _ = Describe("Amounts in kinds that carry Kubernetes' own types", func() {
	const (
		resources = `{"requests":{"cpu":%q}}`
		env       = `[{"name":"CPUS","valueFrom":{"resourceFieldRef":{"resource":"limits.cpu","divisor":%q}}}]`
		pipeline  = `{"provider":"kueue-job","kueueJob":{"pipelines":[{"name":"sft","image":"trainer:1",%s}]}}`
	)
	create := func(kind, spec string) error {
		o := &unstructured.Unstructured{}
		o.SetGroupVersionKind(platformv1beta1.GroupVersion.WithKind(kind))
		o.SetNamespace("default")
		o.SetGenerateName("amount-")
		var fields map[string]any
		Expect(json.Unmarshal([]byte(spec), &fields)).To(Succeed())
		o.Object["spec"] = fields
		return k8sClient.Create(ctx, o, client.DryRunAll)
	}
	DescribeTable("refuses one the operator could not decode, and keeps the others", func(kind, spec string) {
		Expect(create(kind, fmt.Sprintf(spec, "1e1.5"))).To(MatchError(ContainSubstring("quantities must match the regular expression")))
		for _, amount := range []string{"2", "500m", "1e3", "1.5Gi"} {
			Expect(create(kind, fmt.Sprintf(spec, amount))).To(Succeed(), amount)
		}
	},
		Entry("SandboxService resources", "SandboxService",
			`{"flavor":"Native","native":{},"auth":{"serviceAccounts":[{"name":"a","namespace":"default"}]},"callers":["default"],"resources":`+resources+`}`),
		Entry("PipelineBinding eval env", "PipelineBinding",
			`{"workflowTemplates":{},"eval":{"args":["a"],"sandboxServiceRef":"s","serviceAccountName":"x","env":`+env+`}}`),
		Entry("PipelineClass resources", "PipelineClass", strings.Replace(pipeline, "%s", `"resources":`+resources, 1)),
		Entry("PipelineClass env", "PipelineClass", strings.Replace(pipeline, "%s", `"env":`+env, 1)),
		Entry("ServingClass cache size", "ServingClass",
			`{"provider":"nim","nim":{"authSecretName":"a","imagePullSecretName":"b","cacheSize":%q}}`),
		Entry("ServingClass env", "ServingClass",
			`{"provider":"nim","nim":{"authSecretName":"a","imagePullSecretName":"b","env":`+env+`}}`),
	)
})
