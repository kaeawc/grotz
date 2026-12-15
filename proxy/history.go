package main

// The history of calls, one row each in a Neon Postgres database. `proxy serve` has only loopback,
// so it writes records as JSON lines to a pipe, and `proxy history`, started by `proxy listen`
// outside the new namespace, sends them to Neon over HTTP. Nothing here may slow down or fail a call.

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

const metadataHeader = "build.bazel.remote.execution.v2.requestmetadata-bin"

// clientHeader says who is calling, as owner/repo/kind. It is recorded and never used to decide anything.
const clientHeader = "x-grotz-client"

const maxClient = 200

// requestMetadata is what Bazel says about the action behind a call.
type requestMetadata struct {
	Tool          string `json:"tool,omitempty"`
	ToolVersion   string `json:"tool_version,omitempty"`
	ActionID      string `json:"action_id,omitempty"`
	Invocation    string `json:"invocation,omitempty"`
	Correlated    string `json:"correlated,omitempty"`
	Mnemonic      string `json:"mnemonic,omitempty"`
	Target        string `json:"target,omitempty"`
	Configuration string `json:"configuration,omitempty"`
}

// record is one row of the table calls. The JSON names are its columns; a missing one is null.
type record struct {
	At          time.Time `json:"at"`
	Method      string    `json:"method"`
	Status      *int      `json:"status,omitempty"`
	Millis      int64     `json:"millis"`
	BytesIn     int64     `json:"bytes_in"`
	BytesOut    int64     `json:"bytes_out"`
	Client      string    `json:"client,omitempty"`
	QueueMillis *int64    `json:"queue_ms,omitempty"`
	requestMetadata
}

// clean keeps a value storable: Postgres text can't hold NUL, and a long value would only bloat rows.
func clean(s string) string {
	s = strings.ReplaceAll(s, "\x00", "")
	if len(s) > 1024 {
		s = s[:1024]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}

// cleanClient keeps only printable ASCII of what the caller says it is, trimmed and at most maxClient
// bytes. Nothing else can be trusted to be storable or worth keeping.
func cleanClient(s string) string {
	kept := make([]byte, 0, min(len(s), maxClient))
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x20 && s[i] <= 0x7e {
			kept = append(kept, s[i])
		}
	}
	s = strings.TrimSpace(string(kept))
	if len(s) > maxClient {
		s = strings.TrimSpace(s[:maxClient])
	}
	return s
}

// decodeMetadata reads the header by hand (it is a small protocol buffer). Anything malformed gives
// no metadata at all.
func decodeMetadata(header string) requestMetadata {
	if header == "" {
		return requestMetadata{}
	}
	// gRPC sends binary headers in base64, with or without padding.
	data, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(header, "="))
	if err != nil {
		return requestMetadata{}
	}
	var m requestMetadata
	err = eachField(data, func(field uint64, value []byte) error {
		switch field {
		case 1: // tool_details
			return eachField(value, func(field uint64, value []byte) error {
				switch field {
				case 1:
					m.Tool = clean(string(value))
				case 2:
					m.ToolVersion = clean(string(value))
				}
				return nil
			})
		case 2:
			m.ActionID = clean(string(value))
		case 3:
			m.Invocation = clean(string(value))
		case 4:
			m.Correlated = clean(string(value))
		case 5:
			m.Mnemonic = clean(string(value))
		case 6:
			m.Target = clean(string(value))
		case 7:
			m.Configuration = clean(string(value))
		}
		return nil
	})
	if err != nil {
		return requestMetadata{}
	}
	return m
}

var errMalformed = errors.New("malformed protocol buffer")

// eachField calls f with every length-delimited field of a protocol buffer and skips the others.
func eachField(data []byte, f func(field uint64, value []byte) error) error {
	for len(data) > 0 {
		tag, n := uvarint(data)
		if n == 0 {
			return errMalformed
		}
		data = data[n:]
		switch tag & 7 {
		case 0: // varint
			if _, n = uvarint(data); n == 0 {
				return errMalformed
			}
			data = data[n:]
		case 1: // 64 bits
			if len(data) < 8 {
				return errMalformed
			}
			data = data[8:]
		case 5: // 32 bits
			if len(data) < 4 {
				return errMalformed
			}
			data = data[4:]
		case 2:
			size, n := uvarint(data)
			if n == 0 || size > uint64(len(data)-n) {
				return errMalformed
			}
			value := data[n : n+int(size)]
			data = data[n+int(size):]
			if err := f(tag>>3, value); err != nil {
				return err
			}
		default:
			return errMalformed
		}
	}
	return nil
}

// uvarint returns the value and its length, or a length of 0 if there is none.
func uvarint(data []byte) (uint64, int) {
	var v uint64
	for i := 0; i < len(data) && i < 10; i++ {
		v |= uint64(data[i]&0x7f) << (7 * i)
		if data[i] < 0x80 {
			return v, i + 1
		}
	}
	return 0, 0
}

// grpcStatus is the status in the trailers, or in the headers of a trailers-only answer. After
// httputil.ReverseProxy is done, both are in the response's header map.
func grpcStatus(h http.Header) *int {
	for _, key := range []string{"Grpc-Status", http.TrailerPrefix + "Grpc-Status"} {
		if v := h.Get(key); v != "" {
			var status int
			if _, err := fmt.Sscan(v, &status); err == nil {
				return &status
			}
		}
	}
	return nil
}

// countingBody counts what the caller sends. The transport reads it on its own goroutine.
type countingBody struct {
	io.ReadCloser
	n atomic.Int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(int64(n))
	return n, err
}

// countingWriter counts what the caller gets. Unwrap lets http.ResponseController reach the real
// writer, so flushing and trailers work as before.
type countingWriter struct {
	http.ResponseWriter
	n int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.n += int64(n)
	return n, err
}

func (w *countingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// recorder hands records to one goroutine that writes them to the pipe, and drops them when it
// falls behind, so that a call never waits for the history.
type recorder struct {
	records chan record
	dropped atomic.Int64
	stop    chan struct{}
	done    chan struct{}
	closing sync.Once
}

func newRecorder(out io.WriteCloser) *recorder {
	rec := &recorder{records: make(chan record, 4096), stop: make(chan struct{}), done: make(chan struct{})}
	go rec.write(out)
	return rec
}

// serve forwards one call and records it.
func (rec *recorder) serve(next http.Handler, w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var in *countingBody
	if r.Body != nil && r.Body != http.NoBody {
		in = &countingBody{ReadCloser: r.Body}
		r.Body = in
	}
	out := &countingWriter{ResponseWriter: w}
	sniff := newQueueSniffer(r.URL.Path)
	var response http.ResponseWriter = out
	if sniff != nil {
		response = &sniffWriter{ResponseWriter: out, sniff: sniff}
	}
	// Deferred: ReverseProxy ends a call that was cut off with a panic (http.ErrAbortHandler), and
	// those are worth a row too.
	defer func() {
		call := record{
			At:              start.UTC(),
			Method:          clean(r.URL.Path),
			Status:          grpcStatus(w.Header()),
			Millis:          time.Since(start).Milliseconds(),
			BytesOut:        out.n,
			Client:          cleanClient(lastValue(r.Header, clientHeader)),
			requestMetadata: decodeMetadata(r.Header.Get(metadataHeader)),
		}
		if sniff != nil {
			call.QueueMillis = sniff.queueMs
		}
		if in != nil {
			call.BytesIn = in.n.Load()
		}
		rec.add(call)
	}()
	next.ServeHTTP(response, r)
}

func (rec *recorder) add(call record) {
	select {
	case rec.records <- call:
	default:
		rec.dropped.Add(1)
	}
}

func (rec *recorder) write(out io.WriteCloser) {
	defer close(rec.done)
	defer out.Close() // the history sends what it has when it reads the end
	encoder := json.NewEncoder(out)
	broken := false
	put := func(call record) {
		if broken {
			rec.dropped.Add(1)
		} else if err := encoder.Encode(call); err != nil {
			log.Printf("history: %v; no more calls are recorded", err)
			broken = true
			rec.dropped.Add(1)
		}
	}
	for {
		select {
		case call := <-rec.records:
			put(call)
		case <-rec.stop:
			for {
				select {
				case call := <-rec.records:
					put(call)
				default:
					return
				}
			}
		}
	}
}

// close writes what is waiting, for at most a few seconds, and ends the pipe.
func (rec *recorder) close() {
	rec.closing.Do(rec.finish)
}

func (rec *recorder) finish() {
	close(rec.stop)
	select {
	case <-rec.done:
	case <-time.After(5 * time.Second):
	}
	if n := rec.dropped.Load(); n > 0 {
		log.Printf("history: %d calls were not recorded", n)
	}
}

const schema = `create table if not exists calls (
  at timestamptz not null,
  method text not null,
  status int,
  millis int not null,
  bytes_in bigint not null,
  bytes_out bigint not null,
  tool text,
  tool_version text,
  action_id text,
  invocation text,
  correlated text,
  mnemonic text,
  target text,
  configuration text,
  client text,
  queue_ms bigint
)`

// The table may be older than the columns: create table if not exists leaves it as it is.
const schemaClient = `alter table calls add column if not exists client text`

const schemaQueue = `alter table calls add column if not exists queue_ms bigint`

var schemaIndexes = []string{
	`create index if not exists calls_invocation on calls (invocation)`,
	`create index if not exists calls_at on calls (at)`,
}

const insert = `insert into calls (at, method, status, millis, bytes_in, bytes_out, tool, tool_version,
  action_id, invocation, correlated, mnemonic, target, configuration, client, queue_ms)
select at, method, status, millis, bytes_in, bytes_out, tool, tool_version,
  action_id, invocation, correlated, mnemonic, target, configuration, client, queue_ms
from json_populate_recordset(null::calls, $1::json)`

// neon runs one query at a time through Neon's SQL over HTTP, the way its serverless driver does.
type neon struct {
	endpoint   string
	connection string // holds the password: never in a log
	secrets    []string
	client     *http.Client
}

func newNeon(databaseURL string) (*neon, error) {
	u, err := url.Parse(databaseURL)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("DATABASE_URL is not a postgresql:// URL") // not err: it would quote it
	}
	n := &neon{
		endpoint:   "https://" + u.Hostname() + "/sql",
		connection: databaseURL,
		secrets:    []string{databaseURL},
		client:     &http.Client{Timeout: 10 * time.Second},
	}
	if password, ok := u.User.Password(); ok && password != "" {
		n.secrets = append(n.secrets, password)
	}
	return n, nil
}

// redact keeps the connection string and password out of a message, in case one is quoted.
func (n *neon) redact(s string) string {
	for _, secret := range n.secrets {
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}
	return s
}

func (n *neon) query(query string, params ...any) error {
	if params == nil {
		params = []any{}
	}
	body, err := json.Marshal(map[string]any{"query": query, "params": params})
	if err != nil {
		return err
	}
	request, err := http.NewRequest(http.MethodPost, n.endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("bad endpoint")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Neon-Connection-String", n.connection)
	response, err := n.client.Do(request)
	if err != nil {
		var urlError *url.Error
		if errors.As(err, &urlError) {
			err = urlError.Err
		}
		return errors.New(n.redact(err.Error()))
	}
	defer response.Body.Close()
	text, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	if response.StatusCode == http.StatusOK {
		return nil
	}
	// A database error is 400 with {"message": ...}; anything else is text.
	var failure struct {
		Message string `json:"message"`
	}
	message := strings.TrimSpace(string(text))
	if json.Unmarshal(text, &failure) == nil && failure.Message != "" {
		message = failure.Message
	}
	if len(message) > 300 {
		message = message[:300]
	}
	return fmt.Errorf("HTTP %d: %s", response.StatusCode, n.redact(message))
}

type querier interface {
	query(query string, params ...any) error
}

type batcher struct {
	db       querier
	size     int
	interval time.Duration
	backoff  []time.Duration // the waits between tries
	logf     func(format string, args ...any)
	ready    bool // the table exists
}

// send inserts a batch, trying again a few times, then gives up on it.
func (b *batcher) send(lines [][]byte) {
	if len(lines) == 0 {
		return
	}
	batch := append([]byte{'['}, bytes.Join(lines, []byte{','})...)
	batch = append(batch, ']')
	var err error
	for try := 0; ; try++ {
		if err = b.createTable(); err == nil {
			if err = b.db.query(insert, string(batch)); err == nil {
				return
			}
		}
		if try >= len(b.backoff) {
			break
		}
		time.Sleep(b.backoff[try])
	}
	b.logf("history: dropped %d calls: %v", len(lines), err)
}

func (b *batcher) createTable() error {
	if b.ready {
		return nil
	}
	for _, q := range append([]string{schema, schemaClient, schemaQueue}, schemaIndexes...) {
		if err := b.db.query(q); err != nil {
			return err
		}
	}
	b.ready = true
	return nil
}

// run sends what it reads, in batches, until the end. Memory holds one batch and a few lines.
func (b *batcher) run(in io.Reader) {
	lines := make(chan []byte, b.size)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(in)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		for scanner.Scan() {
			if line := bytes.TrimSpace(scanner.Bytes()); json.Valid(line) {
				lines <- bytes.Clone(line)
			}
		}
		if err := scanner.Err(); err != nil {
			b.logf("history: %v", err)
		}
	}()
	tick := time.NewTicker(b.interval)
	defer tick.Stop()
	var batch [][]byte
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				b.send(batch)
				return
			}
			if batch = append(batch, line); len(batch) >= b.size {
				b.send(batch)
				batch = nil
			}
		case <-tick.C:
			b.send(batch)
			batch = nil
		}
	}
}

// history is `proxy history`: it reads records on standard input until `proxy serve` and start.sh
// have closed the pipe, and ends with 0 whatever Neon did, so it never decides how the machine ends.
func history() error {
	// It stops at the end of its input, after the last batch. start.sh gives it a limit.
	signal.Ignore(syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	db, err := newNeon(os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Printf("history: %v; nothing is recorded", err)
		_, _ = io.Copy(io.Discard, os.Stdin)
		return nil
	}
	b := &batcher{
		db:       db,
		size:     500,
		interval: 5 * time.Second,
		backoff:  []time.Duration{time.Second, 2 * time.Second},
		logf:     log.Printf,
	}
	b.run(os.Stdin)
	return nil
}

// lastValue is a header's last value. Bazel sends every --remote_header it is given, so a value on the
// command line (CI's ".../ci") follows the one in .bazelrc (".../laptop"), and the last one wins.
func lastValue(h http.Header, name string) string {
	v := h.Values(name)
	if len(v) == 0 {
		return ""
	}
	return v[len(v)-1]
}
