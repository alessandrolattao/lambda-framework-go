package framework

import (
	"context"
	"errors"
	"testing"

	"github.com/alessandrolattao/powertools-lambda-go/eventsource"
	"github.com/alessandrolattao/powertools-lambda-go/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errNoOrderID = errors.New("orderId is required")

type orderPaid struct {
	OrderID string `json:"orderId"`
	Amount  int64  `json:"amount"`
}

func (o orderPaid) Validate() error {
	if o.OrderID == "" {
		return errNoOrderID
	}
	return nil
}

func paidEvent(detail string) eventsource.EventBridgeEvent {
	return eventsource.EventBridgeEvent{ID: "evt-1", DetailType: "OrderPaid", Source: "orders", Detail: []byte(detail)}
}

func TestConsumeEventBridge_TheHandlerGetsTheDecodedDetailAndTheEnvelope(t *testing.T) {
	t.Parallel()

	c, _ := testContainer()
	var got EventBridgeEvent[orderPaid]
	h := c.ConsumeEventBridge(func(_ context.Context, _ *Container, e EventBridgeEvent[orderPaid]) error {
		got = e
		return nil
	})

	require.NoError(t, h.Call(lambdaContext(t), paidEvent(`{"orderId":"o-1","amount":1250}`)))
	assert.Equal(t, orderPaid{OrderID: "o-1", Amount: 1250}, got.Detail)
	assert.Equal(t, "evt-1", got.ID)
	assert.Equal(t, "OrderPaid", got.DetailType)
	assert.Equal(t, "orders", got.Source)
	assert.Empty(t, got.ReplayName, "a live delivery has no replay name")
}

func TestConsumeEventBridge_TheHandlerKnowsAReplayFromTheArchive(t *testing.T) {
	t.Parallel()

	c, _ := testContainer()
	var got EventBridgeEvent[orderPaid]
	h := c.ConsumeEventBridge(func(_ context.Context, _ *Container, e EventBridgeEvent[orderPaid]) error {
		got = e
		return nil
	})

	_, err := h.Invoke(lambdaContext(t), []byte(`{"id":"evt-1","detail-type":"OrderPaid","source":"orders","replay-name":"rebuild-2026-12-03","detail":{"orderId":"o-1"}}`))
	require.NoError(t, err)
	assert.Equal(t, "rebuild-2026-12-03", got.ReplayName)
	assert.Equal(t, "o-1", got.Detail.OrderID)
}

func TestConsumeEventBridge_DecodesTheRawPayloadLambdaSends(t *testing.T) {
	t.Parallel()

	c, _ := testContainer()
	var got orderPaid
	h := c.ConsumeEventBridge(func(_ context.Context, _ *Container, e EventBridgeEvent[orderPaid]) error {
		got = e.Detail
		return nil
	})

	out, err := h.Invoke(lambdaContext(t), []byte(`{"id":"evt-1","detail-type":"OrderPaid","source":"orders","detail":{"orderId":"o-1","amount":7}}`))
	require.NoError(t, err)
	assert.JSONEq(t, "null", string(out))
	assert.Equal(t, orderPaid{OrderID: "o-1", Amount: 7}, got)
}

func TestConsumeEventBridge_ADetailThatDoesNotParseFailsBeforeTheHandler(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		detail string
		cause  error
	}{
		"Validate rejects it":     {detail: `{"amount":1250}`, cause: errNoOrderID},
		"it does not decode in T": {detail: `{"orderId":42}`},
		"it is not JSON":          {detail: `{"orderId":`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c, _ := testContainer()
			called := false
			h := c.ConsumeEventBridge(func(context.Context, *Container, EventBridgeEvent[orderPaid]) error {
				called = true
				return nil
			})

			err := h.Call(lambdaContext(t), paidEvent(tc.detail))
			require.ErrorIs(t, err, parser.ErrParse)
			if tc.cause != nil {
				require.ErrorIs(t, err, tc.cause)
			}
			assert.Contains(t, err.Error(), "event evt-1 (OrderPaid)")
			assert.False(t, called, "the handler never sees a detail that did not parse")
		})
	}
}

func TestConsumeEventBridge_TheHandlerErrorFailsTheInvocation(t *testing.T) {
	t.Parallel()

	errBusy := errors.New("database busy")
	c, _ := testContainer()
	h := c.ConsumeEventBridge(func(context.Context, *Container, EventBridgeEvent[orderPaid]) error {
		return errBusy
	})

	require.ErrorIs(t, h.Call(lambdaContext(t), paidEvent(`{"orderId":"o-1"}`)), errBusy)
}
