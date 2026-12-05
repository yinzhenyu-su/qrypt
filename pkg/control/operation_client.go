package control

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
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

// SyncOperation starts a Core-side sync long operation (or attaches to one
// when the operation ID and fingerprint match).
func (c *Client) SyncOperation(ctx context.Context, req SyncOperationRequest) (OperationHandleView, error) {
	var out OperationHandleView
	body, err := c.PostJSON(ctx, "/v1/control/sync", req)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("control: decode sync operation: %w", err)
	}
	return out, nil
}

// SyncDryRun runs a Core-side sync plan without creating a handle or writing
// anything. It returns the syncer.Result JSON produced by the Core.
func (c *Client) SyncDryRun(ctx context.Context, req SyncOperationRequest) (json.RawMessage, error) {
	body, err := c.PostJSON(ctx, "/v1/control/sync", req)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(body), nil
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

// OperationHandleGet returns the durable long-operation handle for id.
func (c *Client) OperationHandleGet(ctx context.Context, id string) (OperationHandleView, error) {
	var out OperationHandleView
	body, err := c.Get(ctx, "/v1/control/operations/"+url.PathEscape(id))
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("control: decode operation handle: %w", err)
	}
	return out, nil
}

// OperationHandles lists long-operation handles, optionally filtered by state
// ("pending" asks for handles that still expect progress).
func (c *Client) OperationHandles(ctx context.Context, state string, limit int) (OperationHandleList, error) {
	var out OperationHandleList
	query := url.Values{}
	if state != "" {
		query.Set("state", state)
	}
	if limit > 0 {
		query.Set("limit", fmt.Sprintf("%d", limit))
	}
	path := "/v1/control/operations"
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	body, err := c.Get(ctx, path)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("control: decode operation handles: %w", err)
	}
	return out, nil
}

// OperationHandleWait blocks until the handle reaches a terminal state, the
// caller's timeout expires, or the server's own bound expires. A timeout does
// not cancel the operation.
func (c *Client) OperationHandleWait(ctx context.Context, id string, timeout time.Duration) (OperationHandleWaitResult, error) {
	var out OperationHandleWaitResult
	query := url.Values{}
	if timeout > 0 {
		query.Set("timeout", timeout.String())
	}
	path := "/v1/control/operations/" + url.PathEscape(id) + "/wait"
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	body, err := c.Get(ctx, path)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("control: decode operation handle wait: %w", err)
	}
	return out, nil
}

// OperationHandleCancel asks the Core to stop the work behind a handle. Effects
// already applied are not rolled back.
func (c *Client) OperationHandleCancel(ctx context.Context, id string) (OperationHandleView, error) {
	var out OperationHandleView
	body, err := c.PostJSON(ctx, "/v1/control/operations/"+url.PathEscape(id)+"/cancel", struct{}{})
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("control: decode operation handle cancel: %w", err)
	}
	return out, nil
}

// OperationHandleEvents opens the server-sent event stream for one handle,
// resuming after the given revision (0 streams from the current snapshot).
// The caller must close the returned reader.
func (c *Client) OperationHandleEvents(ctx context.Context, id string, after uint64) (io.ReadCloser, error) {
	path := "/v1/control/events?operation=" + url.QueryEscape(id) + "&after=" + strconv.FormatUint(after, 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url(path), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return nil, newTransportError(path, resp.StatusCode, body)
	}
	return resp.Body, nil
}
