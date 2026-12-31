package main

import (
	"bufio"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/pyed/rtapi"
)

// fakeRtorrent is an rTorrent stand-in that speaks XML-RPC, so handlers run
// against a real *rtapi.Rtorrent. It decodes each call, answers from its
// torrent list, and records the calls and request bodies it saw.
type fakeRtorrent struct {
	t         *testing.T
	answering sync.WaitGroup // the requests being answered
	mu        sync.Mutex
	torrents  rtapi.Torrents
	directory string // directory.default
	downRate  uint64
	upRate    uint64
	limits    [2]uint64               // global down and up rate limits
	totals    [2]uint64               // session uploaded and downloaded bytes
	downTotal map[string]uint64       // d.down.total by hash; d.up.total is UpTotal
	peers     map[string][]bool       // each torrent's peers, true for incoming
	pid       int                     // system.pid, which a restart changes
	freeSpace uint64                  // d.free_diskspace for every active torrent
	spaceOf   map[string]uint64       // d.free_diskspace for some, by hash
	files     map[string][]rtapi.File // by torrent hash
	load      func(body string) *rtapi.Torrent
	stall     chan struct{} // when set, requests wait until it is closed
	// onCall, when set, sees each call's method as the call arrives.
	onCall func(method string)
	// refuseLimits makes setting the global limits fail.
	refuseLimits bool
	// requestLimit is the largest request taken, in bytes, 0 for any, as
	// network.xmlrpc.size_limit.set sets it, up to maxRequestLimit when that
	// is not 0; a larger one gets a fault.
	requestLimit, maxRequestLimit int
	// faults are the calls answered with a fault: a method, or a method and
	// a torrent's hash, as "d.erase HASH", and reasons what the latter say
	// when that is not "refused".
	faults   map[string]bool
	reasons  map[string]string
	requests []string
	calls    []fakeCall
}

type fakeCall struct {
	method string
	args   []string
}

func newFakeRtorrent(t *testing.T, torrents ...*rtapi.Torrent) (*fakeRtorrent, *rtapi.Rtorrent) {
	t.Helper()
	fake := &fakeRtorrent{t: t, torrents: torrents, directory: "/downloads", totals: [2]uint64{3 << 30, 5 << 30}, pid: 1234}
	client, err := rtapi.NewClient("http://rtorrent.test/RPC2")
	if err != nil {
		t.Fatal(err)
	}
	client.HTTPClient = &http.Client{Transport: fake}
	t.Cleanup(fake.answering.Wait)
	return fake, client
}

// RoundTrip answers a request without a connection. A test run makes
// thousands, and connections hold their local ports for minutes: with a few
// runs side by side, Windows has none left.
func (f *fakeRtorrent) RoundTrip(request *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(request.Body)
	request.Body.Close()
	if err != nil {
		return nil, err
	}
	answers := make(chan string, 1)
	f.answering.Go(func() { answers <- f.respond(string(body)) })
	select {
	case answer := <-answers:
		_, answer, _ = strings.Cut(answer, "\r\n\r\n")
		return response(http.StatusOK, answer), nil
	case <-request.Context().Done():
		return nil, request.Context().Err()
	}
}

// listen has the fake answer SCGI requests on a port, as rTorrent does, and
// returns a client that sends them there.
func (f *fakeRtorrent) listen() *rtapi.Rtorrent {
	f.t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		f.t.Fatal(err)
	}
	var connections sync.WaitGroup
	connections.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Go(func() {
				defer conn.Close()
				f.serve(conn)
			})
		}
	})
	f.t.Cleanup(func() {
		listener.Close()
		connections.Wait()
	})
	client, err := rtapi.NewRtorrent(listener.Addr().String())
	if err != nil {
		f.t.Fatal(err)
	}
	return client
}

// onLoad sets the torrent the fake loads for each load request; without it,
// load requests are acknowledged but nothing is loaded.
func (f *fakeRtorrent) onLoad(load func(body string) *rtapi.Torrent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.load = load
}

// set runs change while holding the fake's lock, for tests that change its
// state after requests may have started.
func (f *fakeRtorrent) set(change func(*fakeRtorrent)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *fakeRtorrent) requestsContaining(text string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var matches []string
	for _, request := range f.requests {
		if strings.Contains(request, text) {
			matches = append(matches, request)
		}
	}
	return matches
}

// called returns the arguments of every call to the methods named.
func (f *fakeRtorrent) called(methods ...string) [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var matches [][]string
	for _, call := range f.calls {
		for _, method := range methods {
			if call.method == method {
				matches = append(matches, call.args)
			}
		}
	}
	return matches
}

func (f *fakeRtorrent) countCalls(method string) int {
	return len(f.called(method))
}

func (f *fakeRtorrent) loadCalls() [][]string {
	return f.called("load.start", "load.start_verbose", "load.normal", "load.verbose",
		"load.raw", "load.raw_start", "load.raw_verbose", "load.raw_start_verbose")
}

func (f *fakeRtorrent) serve(conn net.Conn) {
	body, err := readSCGIBody(conn)
	if err != nil {
		f.t.Errorf("read SCGI request: %v", err)
		return
	}
	if _, err := io.WriteString(conn, f.respond(body)); err != nil {
		f.t.Errorf("write SCGI response: %v", err)
	}
}

type xmlrpcCallValue struct {
	String  *string           `xml:"string"`
	Base64  *string           `xml:"base64"`
	I8      *string           `xml:"i8"`
	Array   []xmlrpcCallValue `xml:"array>data>value"`
	Members []struct {
		Name  string          `xml:"name"`
		Value xmlrpcCallValue `xml:"value"`
	} `xml:"struct>member"`
	Text string `xml:",chardata"`
}

func (v xmlrpcCallValue) text() string {
	switch {
	case v.String != nil:
		return *v.String
	case v.Base64 != nil:
		return *v.Base64
	case v.I8 != nil:
		return *v.I8
	}
	return v.Text
}

func (v xmlrpcCallValue) member(name string) xmlrpcCallValue {
	for _, member := range v.Members {
		if member.Name == name {
			return member.Value
		}
	}
	return xmlrpcCallValue{}
}

func texts(values []xmlrpcCallValue) []string {
	result := make([]string, len(values))
	for i, value := range values {
		result[i] = value.text()
	}
	return result
}

func (f *fakeRtorrent) respond(body string) string {
	f.mu.Lock()
	stall := f.stall
	f.mu.Unlock()
	if stall != nil {
		<-stall
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.requestLimit > 0 && len(body) > f.requestLimit {
		return "Status: 200 OK\r\n\r\n<methodResponse><fault><value>" + xmlrpcFault(-503, fmt.Sprintf(
			"Call XML not a proper XML-RPC call.  XML-RPC request too large.  Max allowed is %d bytes", f.requestLimit)) + "</value></fault></methodResponse>"
	}
	f.requests = append(f.requests, body)
	var request struct {
		MethodName string            `xml:"methodName"`
		Params     []xmlrpcCallValue `xml:"params>param>value"`
	}
	if err := xml.Unmarshal([]byte(body), &request); err != nil {
		f.t.Errorf("decode XML-RPC request: %v", err)
		return ""
	}
	if request.MethodName != "system.multicall" {
		value, fault := f.call(request.MethodName, texts(request.Params), body)
		if fault {
			return "Status: 200 OK\r\n\r\n<methodResponse><fault><value>" + value + "</value></fault></methodResponse>"
		}
		return xmlrpcResponse(value)
	}
	if len(request.Params) == 0 {
		f.t.Errorf("system.multicall without calls: %s", body)
		return ""
	}
	results := make([]string, 0, len(request.Params[0].Array))
	for _, call := range request.Params[0].Array {
		value, fault := f.call(call.member("methodName").text(), texts(call.member("params").Array), body)
		if !fault {
			value = xmlrpcArray(value) // system.multicall wraps each result
		}
		results = append(results, value)
	}
	return xmlrpcResponse(xmlrpcArray(results...))
}

// call answers one XML-RPC call and reports whether the answer is a fault.
func (f *fakeRtorrent) call(method string, args []string, body string) (string, bool) {
	f.calls = append(f.calls, fakeCall{method: method, args: args})
	if f.onCall != nil {
		f.onCall(method)
	}
	if f.faults[method] {
		return xmlrpcFault(-503, "refused"), true
	}
	switch method {
	case "system.client_version":
		return xmlrpcString("0.9.8"), false
	case "system.library_version":
		return xmlrpcString("0.13.8"), false
	case "d.multicall2":
		rows := make([]string, len(f.torrents))
		for i, torrent := range f.torrents {
			fields := make([]string, 0, len(args))
			for _, field := range args[min(2, len(args)):] {
				fields = append(fields, f.field(torrent, strings.TrimSuffix(field, "=")))
			}
			rows[i] = xmlrpcArray(fields...)
		}
		return xmlrpcArray(rows...), false
	case "load.start", "load.start_verbose", "load.normal", "load.verbose",
		"load.raw", "load.raw_start", "load.raw_verbose", "load.raw_start_verbose":
		if f.load != nil {
			if torrent := f.load(body); torrent != nil {
				f.torrents = append(f.torrents, torrent)
			}
		}
		return xmlrpcInt(0), false
	case "throttle.global_down.rate":
		return xmlrpcInt(int64(f.downRate)), false
	case "throttle.global_up.rate":
		return xmlrpcInt(int64(f.upRate)), false
	case "throttle.down.max":
		// With no throttle named, the global limit.
		return xmlrpcInt(int64(f.limits[0])), false
	case "throttle.up.max":
		return xmlrpcInt(int64(f.limits[1])), false
	case "throttle.global_up.total":
		return xmlrpcInt(int64(f.totals[0])), false
	case "throttle.global_down.total":
		return xmlrpcInt(int64(f.totals[1])), false
	case "network.listen.port":
		return xmlrpcInt(6890), false
	case "directory.default":
		return xmlrpcString(f.directory), false
	case "system.pid":
		return xmlrpcInt(int64(f.pid)), false
	case "throttle.global_down.max_rate":
		return xmlrpcInt(int64(f.limits[0])), false
	case "throttle.global_up.max_rate":
		return xmlrpcInt(int64(f.limits[1])), false
	case "network.xmlrpc.size_limit.set":
		limit, err := strconv.Atoi(args[1])
		if err != nil {
			return xmlrpcFault(-503, "bad limit"), true
		}
		f.requestLimit = limit
		if f.maxRequestLimit > 0 {
			f.requestLimit = min(limit, f.maxRequestLimit)
		}
		return xmlrpcInt(0), false
	case "throttle.global_down.max_rate.set", "throttle.global_up.max_rate.set":
		limit, err := strconv.ParseUint(args[1], 10, 64)
		if err != nil || f.refuseLimits {
			return xmlrpcFault(-503, "bad limit"), true
		}
		if method == "throttle.global_down.max_rate.set" {
			f.limits[0] = limit
		} else {
			f.limits[1] = limit
		}
		return xmlrpcInt(0), false
	}
	if len(args) == 0 {
		f.t.Errorf("unexpected rTorrent call %s()", method)
		return xmlrpcFault(-500, "unexpected call"), true
	}
	// The remaining calls target one torrent, as HASH or HASH:t0.
	hash, _, _ := strings.Cut(args[0], ":")
	index := -1
	for i, torrent := range f.torrents {
		if strings.EqualFold(torrent.Hash, hash) {
			index = i
		}
	}
	if index < 0 {
		return xmlrpcFault(-501, "Could not find info-hash."), true
	}
	torrent := f.torrents[index]
	if key := method + " " + torrent.Hash; f.faults[key] {
		if reason := f.reasons[key]; reason != "" {
			return xmlrpcFault(-503, reason), true
		}
		return xmlrpcFault(-503, "refused"), true
	}
	switch method {
	case "t.url":
		if torrent.Tracker == nil {
			return xmlrpcFault(-501, "Could not find tracker."), true
		}
		return xmlrpcString(torrent.Tracker.String()), false
	case "d.start", "d.stop", "d.check_hash", "d.tracker_announce":
		return xmlrpcInt(0), false
	case "d.erase":
		f.torrents = append(f.torrents[:index:index], f.torrents[index+1:]...)
		return xmlrpcInt(0), false
	case "d.free_diskspace":
		// rTorrent knows where a torrent's data is only once it opens the
		// torrent; active torrents are open, and the rest here are not.
		if torrent.State != rtapi.Leeching && torrent.State != rtapi.Seeding && torrent.State != rtapi.Error {
			return xmlrpcInt(0), false
		}
		if space, ok := f.spaceOf[torrent.Hash]; ok {
			return xmlrpcInt(int64(space)), false
		}
		return xmlrpcInt(int64(f.freeSpace)), false
	case "d.update_priorities":
		return xmlrpcInt(0), false
	case "d.custom1.set":
		torrent.Label = args[1]
		return xmlrpcInt(0), false
	case "f.multicall":
		rows := make([]string, 0, len(f.files[torrent.Hash]))
		for _, file := range f.files[torrent.Hash] {
			rows = append(rows, xmlrpcArray(xmlrpcString(file.Path), xmlrpcInt(int64(file.Size)),
				xmlrpcInt(int64(file.Chunks)), xmlrpcInt(int64(file.CompletedChunks)), xmlrpcInt(int64(file.Priority))))
		}
		return xmlrpcArray(rows...), false
	case "f.priority.set":
		_, target, _ := strings.Cut(args[0], ":f")
		fileIndex, err := strconv.Atoi(target)
		priority, priorityErr := strconv.Atoi(args[1])
		if err != nil || priorityErr != nil || fileIndex >= len(f.files[torrent.Hash]) {
			return xmlrpcFault(-501, "Could not find file."), true
		}
		f.files[torrent.Hash][fileIndex].Priority = rtapi.FilePriority(priority)
		return xmlrpcInt(0), false
	}
	return f.field(torrent, method), false
}

// field renders the d.* getter rtapi uses for each Torrent field. States are
// rendered as the flags rtapi derives them from.
func (f *fakeRtorrent) field(torrent *rtapi.Torrent, name string) string {
	flag := func(on bool) string {
		if on {
			return xmlrpcInt(1)
		}
		return xmlrpcInt(0)
	}
	state := torrent.State
	switch name {
	case "d.name":
		return xmlrpcString(torrent.Name)
	case "d.hash":
		return xmlrpcString(torrent.Hash)
	case "d.down.rate":
		return xmlrpcInt(int64(torrent.DownRate))
	case "d.up.rate":
		return xmlrpcInt(int64(torrent.UpRate))
	case "d.size_bytes":
		return xmlrpcInt(int64(torrent.Size))
	case "d.completed_bytes":
		return xmlrpcInt(int64(torrent.Completed))
	case "d.ratio":
		return xmlrpcInt(int64(torrent.Ratio * 1000))
	case "d.up.total":
		return xmlrpcInt(int64(torrent.UpTotal))
	case "d.load_date":
		return xmlrpcInt(int64(torrent.Age))
	case "d.message":
		return xmlrpcString(torrent.Message)
	case "d.base_path":
		return xmlrpcString(torrent.Path)
	case "d.is_active":
		return flag(state == rtapi.Leeching || state == rtapi.Seeding || state == rtapi.Error)
	case "d.connection_current":
		if state == rtapi.Seeding {
			return xmlrpcString("seed")
		}
		return xmlrpcString("leech")
	case "d.complete":
		return flag(state == rtapi.Seeding || state == rtapi.Complete)
	case "d.hashing":
		return flag(state == rtapi.Hashing)
	case "d.custom1":
		return xmlrpcString(torrent.Label)
	case "d.directory":
		return xmlrpcString(torrent.Directory)
	case "d.is_multi_file":
		return flag(torrent.MultiFile)
	case "d.timestamp.finished":
		return xmlrpcInt(int64(torrent.Finished))
	case "d.timestamp.started":
		return xmlrpcInt(int64(torrent.Started))
	case "d.is_private":
		return flag(torrent.Private)
	case "d.tracker_size":
		return xmlrpcInt(int64(torrent.TrackerCount))
	case "d.down.total":
		return xmlrpcInt(int64(f.downTotal[torrent.Hash]))
	case "d.chunk_size":
		return xmlrpcInt(1)
	case "d.wanted_chunks":
		// With chunks of a byte, what is left: all that is missing, unless the
		// torrent says that files are skipped.
		switch {
		case torrent.Partial || state == rtapi.Seeding || state == rtapi.Complete:
			return xmlrpcInt(0)
		case torrent.Left > 0:
			return xmlrpcInt(int64(torrent.Left))
		}
		return xmlrpcInt(int64(max(torrent.Size-min(torrent.Completed, torrent.Size), 1)))
	case "d.peers_connected":
		return xmlrpcInt(int64(torrent.Peers))
	case "d.peers_complete":
		return xmlrpcInt(int64(torrent.Seeds))
	case "p.multicall=,p.is_incoming":
		peers := make([]string, len(f.peers[torrent.Hash]))
		for i, incoming := range f.peers[torrent.Hash] {
			peers[i] = xmlrpcArray(flag(incoming))
		}
		return xmlrpcArray(peers...)
	}
	f.t.Errorf("unexpected torrent field %s", name)
	return xmlrpcString("")
}

func readSCGIBody(r io.Reader) (string, error) {
	reader := bufio.NewReader(r)
	lengthText, err := reader.ReadString(':')
	if err != nil {
		return "", err
	}
	length, err := strconv.Atoi(strings.TrimSuffix(lengthText, ":"))
	if err != nil {
		return "", err
	}
	headers := make([]byte, length+1) // the netstring ends with a comma
	if _, err := io.ReadFull(reader, headers); err != nil {
		return "", err
	}
	fields := strings.Split(string(headers[:length]), "\x00")
	if len(fields) < 2 || fields[0] != "CONTENT_LENGTH" {
		return "", fmt.Errorf("SCGI headers must start with CONTENT_LENGTH: %q", fields)
	}
	size, err := strconv.Atoi(fields[1])
	if err != nil {
		return "", err
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(reader, body); err != nil {
		return "", err
	}
	return string(body), nil
}

func xmlrpcResponse(value string) string {
	return "Status: 200 OK\r\nContent-Type: text/xml\r\n\r\n" +
		`<?xml version="1.0"?><methodResponse><params><param><value>` + value +
		`</value></param></params></methodResponse>`
}

func xmlrpcArray(values ...string) string {
	var body strings.Builder
	body.WriteString("<array><data>")
	for _, value := range values {
		body.WriteString("<value>" + value + "</value>")
	}
	body.WriteString("</data></array>")
	return body.String()
}

func xmlrpcFault(code int, message string) string {
	return fmt.Sprintf(`<struct><member><name>faultCode</name><value><i4>%d</i4></value></member>`+
		`<member><name>faultString</name><value>%s</value></member></struct>`, code, xmlrpcString(message))
}

func xmlrpcString(text string) string {
	var escaped strings.Builder
	_ = xml.EscapeText(&escaped, []byte(text))
	return "<string>" + escaped.String() + "</string>"
}

func xmlrpcInt(n int64) string { return fmt.Sprintf("<i8>%d</i8>", n) }
