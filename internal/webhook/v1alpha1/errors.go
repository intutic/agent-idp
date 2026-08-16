/*
Copyright 2026 Agent-IDP Authors.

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

package v1alpha1

import (
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// denyf builds an admission-denial error carrying exactly the given message.
//
// controller-runtime's webhook layer special-cases any returned error that unwraps to
// apierrors.APIStatus (via errors.As): when it finds one, it builds the admission response
// from THAT status's own Message field, discarding any fmt.Errorf("context: %w", err)
// wrapping text entirely. Since every cross-resource lookup in these validators calls
// client.Get — which returns exactly such an APIStatus error on NotFound — naively wrapping
// it with added context silently loses that context on the wire. denyf sidesteps this by
// constructing a fresh error whose own message already includes whatever context is needed;
// nothing about it is unwrapped, so nothing gets stripped.
func denyf(format string, args ...any) error {
	return apierrors.NewBadRequest(fmt.Sprintf(format, args...))
}
