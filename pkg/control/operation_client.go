package control

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
)

// OperationGet returns the durable record for one write operation ID.
func (c *Client) OperationGet(ctx context.Context, id string) (OperationView, error) {
	var out OperationView
	body, err := c.Get(ctx, "/v1/operations/"+url.PathEscape(id))
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("control: decode operation: %w", err)
	}
	return out, nil
}

// ReconcileOperations re-checks pending records and, when Apply is set,
// settles the verified ones. The Core never executes a remote write for it.
func (c *Client) ReconcileOperations(ctx context.Context, req ReconcileRequest) (ReconcileReport, error) {
	var out ReconcileReport
	body, err := c.PostJSON(ctx, "/v1/operations/reconcile", req)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("control: decode reconciliation: %w", err)
	}
	return out, nil
}

// OperationsList returns the durable operation records, optionally filtered by
// state ("pending" asks for records that still need recovery or
// reconciliation).
func (c *Client) OperationsList(ctx context.Context, state string, limit int) (OperationsList, error) {
	var out OperationsList
	query := url.Values{}
	if state != "" {
		query.Set("state", state)
	}
	if limit > 0 {
		query.Set("limit", fmt.Sprintf("%d", limit))
	}
	path := "/v1/operations"
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	body, err := c.Get(ctx, path)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("control: decode operations: %w", err)
	}
	return out, nil
}
