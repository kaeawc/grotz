package main

import (
	"encoding/binary"
	"net/http"
	"strings"
)

const (
	executePathSuffix = "Execution/Execute"
	// An Execute response can inline outputs; anything larger than this is not inspected.
	maxSniffFrame = 4 << 20
)

// queueSniffer reassembles the gRPC response frames of an Execute call and reads the operation's
// queue wait from the final ExecuteResponse: execution_metadata.worker_start_timestamp minus
// queued_timestamp. It is best-effort and never affects the call.
type queueSniffer struct {
	buf      []byte
	disabled bool
	queueMs  *int64
}

func newQueueSniffer(path string) *queueSniffer {
	if !strings.HasSuffix(path, executePathSuffix) {
		return nil
	}
	return &queueSniffer{}
}

func (s *queueSniffer) Write(p []byte) {
	if s == nil || s.disabled {
		return
	}
	if len(s.buf)+len(p) > maxSniffFrame+5 {
		s.disabled = true
		s.buf = nil
		return
	}
	s.buf = append(s.buf, p...)
	for len(s.buf) >= 5 {
		if s.buf[0] != 0 {
			s.disabled = true
			s.buf = nil
			return
		}
		size := int(binary.BigEndian.Uint32(s.buf[1:5]))
		if size > maxSniffFrame {
			s.disabled = true
			s.buf = nil
			return
		}
		if len(s.buf) < 5+size {
			return
		}
		if ms := operationQueueMillis(s.buf[5 : 5+size]); ms != nil {
			s.queueMs = ms
		}
		s.buf = s.buf[5+size:]
	}
}

// sniffWriter passes writes through to the response's writer while queueSniffer sees them.
type sniffWriter struct {
	http.ResponseWriter
	sniff *queueSniffer
}

func (w *sniffWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		w.sniff.Write(p[:n])
	}
	return n, err
}

func (w *sniffWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// operationQueueMillis reads google.longrunning.Operation.response (5) -> Any.value (2) ->
// ExecuteResponse.result (1) -> ActionResult.execution_metadata (9) -> queued_timestamp (2) and
// worker_start_timestamp (3).
func operationQueueMillis(operation []byte) *int64 {
	response := lengthField(operation, 5)
	if response == nil {
		return nil
	}
	executeResponse := lengthField(response, 2) // google.protobuf.Any.value
	if executeResponse == nil {
		return nil
	}
	result := lengthField(executeResponse, 1)
	if result == nil {
		return nil
	}
	metadata := lengthField(result, 9)
	if metadata == nil {
		return nil
	}
	queued, okQueued := timestampField(metadata, 2)
	start, okStart := timestampField(metadata, 3)
	if !okQueued || !okStart {
		return nil
	}
	ms := (start - queued) / int64(1e6)
	if ms < 0 {
		ms = 0
	}
	return &ms
}

// lengthField returns the last length-delimited field with the given number.
func lengthField(data []byte, want uint64) []byte {
	var out []byte
	_ = eachField(data, func(field uint64, value []byte) error {
		if field == want {
			out = value
		}
		return nil
	})
	return out
}

// varintField returns the varint field with the given number, if present.
func varintField(data []byte, want uint64) (uint64, bool) {
	var value uint64
	found := false
	for len(data) > 0 {
		tag, n := uvarint(data)
		if n == 0 {
			return 0, false
		}
		data = data[n:]
		switch tag & 7 {
		case 0:
			v, m := uvarint(data)
			if m == 0 {
				return 0, false
			}
			if tag>>3 == want {
				value = v
				found = true
			}
			data = data[m:]
		case 1:
			if len(data) < 8 {
				return 0, false
			}
			data = data[8:]
		case 5:
			if len(data) < 4 {
				return 0, false
			}
			data = data[4:]
		case 2:
			size, m := uvarint(data)
			if m == 0 || size > uint64(len(data)-m) {
				return 0, false
			}
			data = data[m+int(size):]
		default:
			return 0, false
		}
	}
	return value, found
}

// timestampField returns a google.protobuf.Timestamp field of data in Unix nanoseconds.
func timestampField(data []byte, want uint64) (int64, bool) {
	timestamp := lengthField(data, want)
	if timestamp == nil {
		return 0, false
	}
	seconds, ok := varintField(timestamp, 1)
	if !ok {
		return 0, false
	}
	nanos, _ := varintField(timestamp, 2)
	return int64(seconds)*int64(1e9) + int64(nanos), true
}
