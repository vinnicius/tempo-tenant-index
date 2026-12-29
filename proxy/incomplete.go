package main

import (
	"bytes"
	"encoding/binary"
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
// Each missing parent gets a labelled placeholder span, to show where the gap
// is: Grafana shows the message only in its Trace ID query type. It only uses the answer and never queries Tempo again.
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

	gaps, partial, err := findGaps(body)
	if err != nil {
		slog.Error("failed to check the trace", "path", resp.Request.URL.Path, "error", err)
	} else if len(gaps) > 0 {
		missing := 0
		for _, g := range gaps {
			missing += g.children
			body = g.appendPlaceholder(body)
		}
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

type spanID [8]byte

// gap is a parent that is not in the trace. Its time range covers its known children.
type gap struct {
	id         spanID
	traceID    []byte
	start, end uint64
	children   int
}

// appendPlaceholder adds a span that stands for the missing parent to an encoded
// TraceByIDResponse, so that its children hang from it. Grafana needs the scope and
// status fields to be present, even if empty.
func (g gap) appendPlaceholder(body []byte) []byte {
	field := func(b []byte, num protowire.Number, content []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(b, num, protowire.BytesType), content)
	}
	span := field(nil, 1, g.traceID)
	span = field(span, 2, g.id[:])
	span = field(span, 5, []byte("missing span")) // name
	span = protowire.AppendFixed64(protowire.AppendTag(span, 7, protowire.Fixed64Type), g.start)
	span = protowire.AppendFixed64(protowire.AppendTag(span, 8, protowire.Fixed64Type), g.end)
	span = field(span, 15, nil) // status

	service := field(nil, 1, []byte("service.name"))
	service = field(service, 2, field(nil, 1, []byte("(not found)")))
	resource := field(nil, 1, service)
	scopeSpans := field(field(nil, 1, nil), 2, span)
	resourceSpans := field(field(nil, 1, resource), 2, scopeSpans)
	return field(body, 1, field(nil, 1, resourceSpans)) // merges into the existing trace
}

// findGaps returns the parents that are not in an encoded TraceByIDResponse, in the
// order they are first mentioned. partial tells whether Tempo itself already marked
// the trace as partial.
func findGaps(body []byte) (gaps []gap, partial bool, err error) {
	ids := map[spanID]struct{}{}
	var parents []gap // one per span that has a parent

	span := func(num protowire.Number, v []byte) error {
		if num != 2 { // spans
			return nil
		}
		parent := gap{children: 1}
		err := fields(v, func(num protowire.Number, v []byte) error {
			switch {
			case num == 1: // trace_id
				parent.traceID = v
			case num == 2 && len(v) == 8: // span_id
				ids[spanID(v)] = struct{}{}
			case num == 4 && len(v) == 8: // parent_span_id
				parent.id = spanID(v)
			case num == 7 && len(v) == 8: // start_time_unix_nano
				parent.start = binary.LittleEndian.Uint64(v)
			case num == 8 && len(v) == 8: // end_time_unix_nano
				parent.end = binary.LittleEndian.Uint64(v)
			}
			return nil
		})
		if parent.id != (spanID{}) {
			parents = append(parents, parent)
		}
		return err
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
	trace := inside(1, inside(1, inside(2, span))) // trace.resource_spans.scope_spans
	err = fields(body, func(num protowire.Number, v []byte) error {
		if num == 3 { // status
			partial = len(v) == 1 && v[0] == 1
		}
		return trace(num, v)
	})

	position := map[spanID]int{}
	for _, p := range parents {
		if _, ok := ids[p.id]; ok {
			continue
		}
		if at, ok := position[p.id]; ok {
			g := &gaps[at]
			g.children++
			g.start, g.end = min(g.start, p.start), max(g.end, p.end)
			continue
		}
		position[p.id] = len(gaps)
		gaps = append(gaps, p)
	}
	return gaps, partial, err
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
