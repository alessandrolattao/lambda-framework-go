// Command orders-events is the EventBridge Lambda the end-to-end tests run: it
// marks orders paid when an OrderPaid event arrives, and fails on anything it
// cannot handle, so that EventBridge retries it and sends it to the DLQ.
package main

import (
	"context"
	"errors"
	"fmt"
	"uuid"

	"github.com/aws/aws-lambda-go/lambda"

	"github.com/alessandrolattao/lambda-framework-go/framework"
)

var (
	errUnknownEvent  = errors.New("unknown detail-type")
	errOrderNotFound = errors.New("order not found")
	errNoOrderID     = errors.New("orderId is required")
)

// orderPaid is the detail of an OrderPaid event.
type orderPaid struct {
	OrderID uuid.UUID `json:"orderId"`
}

// Validate is called by the framework once the detail is decoded.
func (o orderPaid) Validate() error {
	if o.OrderID == uuid.Nil() {
		return errNoOrderID
	}
	return nil
}

func main() {
	c := framework.New()
	lambda.Start(c.ConsumeEventBridge(handle))
}

func handle(ctx context.Context, c *framework.Container, e framework.EventBridgeEvent[orderPaid]) error {
	if e.DetailType != "OrderPaid" {
		return fmt.Errorf("%w %q", errUnknownEvent, e.DetailType)
	}
	detail := e.Detail

	db, err := c.DB(ctx)
	if err != nil {
		return err
	}
	tag, err := db.Exec(ctx, "UPDATE orders SET status = 'paid' WHERE id = $1", detail.OrderID)
	if err != nil {
		return fmt.Errorf("mark order %s paid: %w", detail.OrderID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("mark order %s paid: %w", detail.OrderID, errOrderNotFound)
	}
	c.Logger.InfoContext(ctx, "order paid", "orderId", detail.OrderID, "replayName", e.ReplayName)
	return nil
}
