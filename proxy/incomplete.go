package main

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
)

const (
	missingHeader = "X-Trace-Missing-Parents" // how many spans point to a parent that did not come back
	protobufType  = "application/protobuf"    // what Grafana asks for
	maxCheckBody  = 64 << 20                  // larger traces go through unchecked
)

// warnIfIncomplete marks a trace as partial when some span's parent is not in it.
// It only inspects the answer and never queries Tempo again.
func warnIfIncomplete(resp *http.Response) error {
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), protobufType) {
		return nil
	}
	upstream := resp.Body
	body, err := io.ReadAll(io.LimitReader(upstream, maxCheckBody+1))
	if err != nil {
		return err
	}
	if len(body) > maxCheckBody {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), upstream), upstream}
		return nil
	}
	upstream.Close()

	missing, partial, err := missingParents(body)
	if err != nil {
		slog.Error("failed to check the trace", "path", resp.Request.URL.Path, "error", err)
	} else if missing > 0 {
		slog.Warn("trace may be incomplete", "path", resp.Request.URL.Path, "missing_parents", missing)
		resp.Header.Set(missingHeader, strconv.Itoa(missing))
		if !partial { // otherwise keep Tempo's own message
			body = appendPartial(body, missing)
		}
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

// appendPartial sets status and message in an encoded TraceByIDResponse. In protobuf,
// appending fields to a message sets them, so the trace itself is not decoded or copied.
func appendPartial(body []byte, missing int) []byte {
	body = protowire.AppendTag(body, 3, protowire.VarintType) // status
	body = protowire.AppendVarint(body, 1)                    // PARTIAL
	body = protowire.AppendTag(body, 4, protowire.BytesType)  // message
	return protowire.AppendString(body, fmt.Sprintf("This trace may be incomplete: the parent of %d span(s) was not found. "+
		"Some parts may be unavailable or may not have arrived yet.", missing))
}

// missingParents counts the spans whose parent is not in an encoded TraceByIDResponse.
// partial tells whether Tempo itself already marked the trace as partial.
func missingParents(body []byte) (missing int, partial bool, err error) {
	type spanID [8]byte
	ids := map[spanID]struct{}{}
	var parents []spanID

	span := func(num protowire.Number, v []byte) error {
		if len(v) != len(spanID{}) {
			return nil
		}
		switch id := spanID(v); num {
		case 2: // span_id
			ids[id] = struct{}{}
		case 4: // parent_span_id
			if id != (spanID{}) {
				parents = append(parents, id)
			}
		}
		return nil
	}
	// inside visits the fields of every submessage that has the given number.
	inside := func(want protowire.Number, visit func(protowire.Number, []byte) error) func(protowire.Number, []byte) error {
		return func(num protowire.Number, v []byte) error {
			if num != want {
				return nil
			}
			return fields(v, visit)
		}
	}
	trace := inside(1, inside(1, inside(2, inside(2, span)))) // trace.resource_spans.scope_spans.spans
	err = fields(body, func(num protowire.Number, v []byte) error {
		if num == 3 { // status
			partial = len(v) == 1 && v[0] == 1
		}
		return trace(num, v)
	})
	for _, p := range parents {
		if _, ok := ids[p]; !ok {
			missing++
		}
	}
	return missing, partial, err
}

// fields calls visit for each field of an encoded message: with the content of
// length-delimited fields, and with the encoded value of the others.
func fields(b []byte, visit func(protowire.Number, []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		n = protowire.ConsumeFieldValue(num, typ, b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		v := b[:n]
		if typ == protowire.BytesType {
			v, _ = protowire.ConsumeBytes(b)
		}
		if err := visit(num, v); err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}
