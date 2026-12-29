package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func field(num protowire.Number, content []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, num, protowire.BytesType), content)
}

// traceBody encodes a TraceByIDResponse with one resource per [span ID, parent ID] pair; 0 means no parent.
func traceBody(spans ...[2]uint64) []byte {
	var trace []byte
	for _, s := range spans {
		span := field(1, make([]byte, 16))
		span = append(span, field(2, binary.BigEndian.AppendUint64(nil, s[0]))...)
		if s[1] != 0 {
			span = append(span, field(4, binary.BigEndian.AppendUint64(nil, s[1]))...)
		}
		span = append(span, field(5, []byte("operation"))...)
		span = protowire.AppendFixed64(protowire.AppendTag(span, 7, protowire.Fixed64Type), 100-s[0])
		span = protowire.AppendFixed64(protowire.AppendTag(span, 8, protowire.Fixed64Type), 100+s[0])
		trace = append(trace, field(1, append(field(1, nil), field(2, field(2, span))...))...)
	}
	return field(1, trace)
}

func TestWarnIfIncomplete(t *testing.T) {
	complete := traceBody([2]uint64{3, 2}, [2]uint64{1, 0}, [2]uint64{2, 1}) // children may come first
	broken := traceBody([2]uint64{1, 0}, [2]uint64{3, 2}, [2]uint64{4, 2}, [2]uint64{5, 4})
	tempoPartial := append(bytes.Clone(broken), 3<<3, 1)
	for _, c := range []struct {
		name, path, contentType string
		status                  int
		body                    []byte
		missing                 string
		marked                  bool // status and message added by the proxy
	}{
		{"complete trace", "/api/v2/traces/a", protobufType, 200, complete, "", false},
		{"missing parent", "/api/v2/traces/a", protobufType, 200, broken, "2", true},
		{"Tempo already said partial", "/api/v2/traces/a", protobufType, 200, tempoPartial, "2", false},
		{"corrupt answer", "/api/v2/traces/a", protobufType, 200, broken[:len(broken)-3], "", false},
		{"JSON goes unchecked", "/api/v2/traces/a", "application/json", 200, broken, "", false},
		{"v1 goes unchecked", "/api/traces/a", protobufType, 200, broken, "", false},
		{"filtered trace goes unchecked", "/api/v2/traces/a?q=%7Bname%3D%22x%22%7D", protobufType, 200, broken, "", false},
		{"error answer", "/api/v2/traces/a", protobufType, 500, broken, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dataQueries := 0
			tempo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get(orgHeader) == "index" {
					io.WriteString(w, indexBody("a"))
					return
				}
				dataQueries++
				w.Header().Set("Content-Type", c.contentType)
				w.WriteHeader(c.status)
				w.Write(c.body)
			}))
			defer tempo.Close()
			u, _ := url.Parse(tempo.URL)
			rec := httptest.NewRecorder()
			newProxy(u, options{indexTenant: "index"}).ServeHTTP(rec, httptest.NewRequest("GET", c.path, nil))

			want := bytes.Clone(c.body)
			if c.missing != "" {
				// Spans 3 and 4 lost the same parent, 2: one placeholder, covering both.
				want = gap{id: spanID{7: 2}, traceID: make([]byte, 16), start: 96, end: 104}.appendPlaceholder(want)
				if gaps, partial, err := findGaps(rec.Body.Bytes()); len(gaps) > 0 || !partial || err != nil {
					t.Errorf("gaps=%v partial=%v err=%v, want the placeholder to fill the gap", gaps, partial, err)
				}
			}
			if c.marked {
				want = appendPartial(want, 2)
			}
			if rec.Code != c.status || !bytes.Equal(rec.Body.Bytes(), want) || rec.Header().Get(missingHeader) != c.missing {
				t.Errorf("status=%d missing=%q body changed=%v", rec.Code, rec.Header().Get(missingHeader), !bytes.Equal(rec.Body.Bytes(), want))
			}
			if dataQueries != 1 {
				t.Errorf("%d data queries, want 1", dataQueries)
			}
		})
	}
}

func BenchmarkFindGaps(b *testing.B) {
	for _, n := range []uint64{100, 10_000} {
		spans := make([][2]uint64, n)
		for i := range spans {
			spans[i] = [2]uint64{uint64(i) + 1, uint64(i)}
		}
		body := traceBody(spans...)
		b.Run(fmt.Sprintf("%d spans", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				findGaps(body)
			}
		})
	}
}
