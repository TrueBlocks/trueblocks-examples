package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// rpcClient is a minimal JSON-RPC client for the two calls this tool needs.
type rpcClient struct {
	url  string
	http *http.Client
}

func newRPCClient(url string, workers int) *rpcClient {
	transport := &http.Transport{
		MaxIdleConns:        workers * 2,
		MaxIdleConnsPerHost: workers * 2,
		IdleConnTimeout:     90 * time.Second,
	}
	return &rpcClient{url: url, http: &http.Client{Transport: transport, Timeout: 5 * time.Minute}}
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (c *rpcClient) call(ctx context.Context, method string, params []any, result any) error {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: http status %d", method, resp.StatusCode)
	}

	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *rpcError       `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return fmt.Errorf("%s: decoding response: %w", method, err)
	}
	if envelope.Error != nil {
		return fmt.Errorf("%s: rpc error %d: %s", method, envelope.Error.Code, envelope.Error.Message)
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(envelope.Result, result)
}

// blockNumber returns the node's latest block.
func (c *rpcClient) blockNumber(ctx context.Context) (uint64, error) {
	var hex string
	if err := c.call(ctx, "eth_blockNumber", nil, &hex); err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimPrefix(hex, "0x"), 16, 64)
}

// blockCounts is what we keep for one block: the number of traces in each transaction.
type blockCounts struct {
	block     uint64
	perTx     []uint64 // traces per transaction, indexed by transaction position
	nTraces   uint64   // traces that belong to a transaction (reward traces excluded)
	nRewards  uint64   // traces with no transaction (pre-Merge block and uncle rewards)
	elapsedMs int64
}

// traceBlock calls trace_block and counts traces per transaction. Only the two fields
// needed to attribute a trace to a transaction are decoded. Traces with no transaction
// hash (block and uncle rewards) are counted separately and not attributed to any transaction.
func (c *rpcClient) traceBlock(ctx context.Context, block uint64) (blockCounts, error) {
	out := blockCounts{block: block}
	if block == 0 {
		return out, nil // genesis has no transactions and is not traceable
	}

	start := time.Now()
	var traces []struct {
		TransactionHash     *string `json:"transactionHash"`
		TransactionPosition *uint64 `json:"transactionPosition"`
	}
	if err := c.call(ctx, "trace_block", []any{fmt.Sprintf("0x%x", block)}, &traces); err != nil {
		return out, err
	}

	for _, t := range traces {
		if t.TransactionHash == nil || t.TransactionPosition == nil {
			out.nRewards++
			continue
		}
		pos := *t.TransactionPosition
		for uint64(len(out.perTx)) <= pos {
			out.perTx = append(out.perTx, 0)
		}
		out.perTx[pos]++
		out.nTraces++
	}
	out.elapsedMs = time.Since(start).Milliseconds()
	return out, nil
}

// traceBlockWithRetry retries transient failures with backoff (1, 2, 4, 8, 16 seconds).
func (c *rpcClient) traceBlockWithRetry(ctx context.Context, block uint64) (blockCounts, error) {
	var lastErr error
	wait := time.Second
	for attempt := 0; attempt < 6; attempt++ {
		bc, err := c.traceBlock(ctx, block)
		if err == nil {
			return bc, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return bc, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return bc, ctx.Err()
		case <-time.After(wait):
		}
		wait *= 2
	}
	return blockCounts{block: block}, lastErr
}
