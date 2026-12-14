package deployment

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// tenantRefusalText stands for a refusal's English text when that text
// spells the platform's addresses, networks, host paths or storages, or the
// refusal has no code to say it by.
const tenantRefusalText = "the platform refused the request; its reason is not shown to this account"

// tenantRefusal is a create's or an evaluation's refusal as a caller outside
// the default tenant reads it (ADR 0136): the server picks that caller's
// nodes from the platform's, and a refusal over a picked node may spell
// where it stands or what it reads from. The refusal keeps its Kind, code
// and node names, loses the params evaluate's tenant view drops
// (withoutFleetParams) and the diagnostics in its chain, and loses its
// English text when that text spells a dropped value or the refusal has no
// code of its own. Refusals the API turns into 503 or 507 by their cause
// pass through unchanged.
func tenantRefusal(err error) error {
	if errors.Is(err, store.ErrBusinessWritesClosed) || errors.Is(err, store.ErrStaleSchedulingGeneration) || store.IsStorageFull(err) {
		return err
	}
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() == "" {
		return withKind(KindOf(err), errors.New(tenantRefusalText))
	}
	params, removed := withoutCodeFleetParams(product.Code(), product.Params())
	text := product.Error()
	if spellsAny(text, removed) {
		text = tenantRefusalText
	}
	return withKind(KindOf(err), messages.NewProductError(product.Code(), text, params))
}
