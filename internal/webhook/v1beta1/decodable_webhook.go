package v1beta1

import (
	"context"
	"net/http"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// SetupDecodableWebhookWithManager registers the one webhook of the kinds that have none of their
// own and carry Kubernetes' resources and env types.
func SetupDecodableWebhookWithManager(mgr ctrl.Manager) {
	mgr.GetWebhookServer().Register("/validate-platform-agentidp-io-v1beta1-decodable",
		&webhook.Admission{Handler: decodable{mgr.GetScheme(), admission.NewDecoder(mgr.GetScheme())}})
}

// +kubebuilder:webhook:path=/validate-platform-agentidp-io-v1beta1-decodable,mutating=false,failurePolicy=fail,sideEffects=None,groups=platform.agentidp.io,resources=sandboxservices;pipelinebindings;pipelineclasses;servingclasses,verbs=create;update,versions=v1beta1,name=vdecodable-v1beta1.kb.io,admissionReviewVersions=v1

// decodable refuses an object the operator could not decode, such as one with the quantity 1e1.5,
// which a CRD's schema accepts and Go does not: stored, it stops the operator's cache of its kind for
// the whole cluster. Other kinds have a CEL rule on each such field; these carry them in maps and
// lists of Kubernetes' own types, where such a rule is over the API server's cost limit. An object
// being deleted is not exempt, or a finalizer would be a way around this.
type decodable struct {
	scheme  *runtime.Scheme
	decoder admission.Decoder
}

func (d decodable) Handle(_ context.Context, req admission.Request) admission.Response {
	obj, err := d.scheme.New(schema.GroupVersionKind(req.Kind))
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	if err := d.decoder.Decode(req, obj); err != nil {
		return admission.Errored(http.StatusUnprocessableEntity, err)
	}
	return admission.Allowed("")
}
