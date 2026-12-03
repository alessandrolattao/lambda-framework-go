package framework

import (
	"context"
	"fmt"

	"github.com/aws/aws-lambda-go/events"

	"github.com/alessandrolattao/powertools-lambda-go/parser"
)

// EventBridgeEvent is an EventBridge event whose detail is already decoded
// into T. The embedded event carries the rest of the envelope (ID,
// DetailType, Source, Time...); its Detail field holds the raw JSON, which
// Detail here replaces.
type EventBridgeEvent[T any] struct {
	events.EventBridgeEvent

	Detail T
}

// ConsumeEventBridge is Consume for an EventBridge consumer that wants the
// detail of the event typed: it decodes the detail into T with the
// Powertools parser, calls T's Validate method when T has one, and only then
// runs the business handler.
//
//	type orderPaid struct {
//		OrderID uuid.UUID `json:"orderId"`
//	}
//
//	func (o orderPaid) Validate() error {
//		if o.OrderID == uuid.Nil() {
//			return errors.New("orderId is required")
//		}
//		return nil
//	}
//
//	func markPaid(ctx context.Context, c *framework.Container, e framework.EventBridgeEvent[orderPaid]) error {
//		// e.Detail.OrderID is there and valid; e.ID, e.DetailType... as usual.
//	}
//
//	lambda.Start(c.ConsumeEventBridge(markPaid))
//
// A detail that does not decode, or that Validate rejects, fails the
// invocation with an error that matches parser.ErrParse and names the event:
// it will not decode on a retry either, so after the retries it lands in the
// DLQ, where it can be read and replayed once the code is fixed.
func (c *Container) ConsumeEventBridge[T any](h func(context.Context, *Container, EventBridgeEvent[T]) error) Consumer[events.EventBridgeEvent] {
	return c.Consume(func(ctx context.Context, c *Container, e events.EventBridgeEvent) error {
		detail, err := parser.EventBridge[T](e)
		if err != nil {
			return fmt.Errorf("event %s (%s): %w", e.ID, e.DetailType, err)
		}
		return h(ctx, c, EventBridgeEvent[T]{EventBridgeEvent: e, Detail: detail})
	})
}
