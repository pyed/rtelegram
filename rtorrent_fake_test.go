package main

import (
	"bufio"
	"cmp"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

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
	session   string                  // session.path
	library   string                  // system.library_version; "" is 0.13.8
	clock     func() time.Time        // its clock; nil is this machine's
	freeSpace uint64                  // d.free_diskspace for every active torrent
	spaceOf   map[string]uint64       // d.free_diskspace for some, by hash
	files     map[string][]rtapi.File // by torrent hash
	metainfo  map[string][]byte       // the .torrent files it keeps, by hash
	runs      map[string]*fakeRun     // by torrent hash
	// trackers are the trackers of torrents, by hash, once they are not just
	// the Tracker of each. tracker, when set, answers for one, by its host,
	// when a torrent is announced to it: with why it refuses the torrent, or
	// "", or not at all. In brackets, it is why the announcement failed instead.
	trackers map[string][]rtapi.Tracker
	tracker  func(host string, torrent *rtapi.Torrent) (refusal string, answers bool)
	// missing are the folders that are not there, nor the one they go in, so
	// that rTorrent cannot make them when it starts a torrent in one.
	missing map[string]bool
	// immovable says why data cannot move, by where it is or where it would
	// go, or why a file of its session cannot change, by its name; protected are the directories no torrent may be in, and moved lists
	// what was moved, as "FROM -> TO".
	immovable map[string]string
	protected map[string]bool
	moved     []string
	// disk, when set, is where this machine has its folder /downloads, in which
	// it makes the files of what it starts then, moves data, and checks it.
	disk string
	// tells has it tell trackers what rTorrent 0.16 does: that a torrent stops,
	// a while after it is asked to stop it, and not when the torrent is gone by
	// then. told counts, by hash, how often it was asked for the trackers of a
	// torrent since that stopped, and untold names those that went too soon.
	tells  bool
	told   map[string]int
	untold []string
	// hears does the same by the clock, for the virtual one of synctest: it is how
	// long trackers take to hear that a torrent stopped, and halted is when each
	// did. Only trackers that ever answered hear of it. begun is when torrents
	// started; one that only just did has nothing to tell.
	hears         time.Duration
	halted, begun map[string]time.Time
	load          func(body string) *rtapi.Torrent
	stall         chan struct{} // when set, requests wait until it is closed
	// onCall, when set, sees each call's method as the call arrives.
	onCall func(method string)
	// refuseOnce fails just the next call of the named method.
	refuseOnce string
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
	// listed counts the values lists were answered with, by getter: what
	// writing them costs rTorrent.
	listed map[string]int
}

// A fakeRun is what an rTorrent knows of whether it runs a torrent, besides the
// torrent's state.
type fakeRun struct {
	started       bool // d.state: it was told to start the torrent, which may not run
	hashingFailed bool // d.hashing_failed
	idle          bool // it does not run, for a torrent in the state Error
	// broken is one it failed to start, which fails again until it is closed.
	broken bool
}

func (f *fakeRtorrent) runOf(torrent *rtapi.Torrent) *fakeRun {
	run := f.runs[torrent.Hash]
	if run == nil {
		run = &fakeRun{}
		if f.runs == nil {
			f.runs = make(map[string]*fakeRun)
		}
		f.runs[torrent.Hash] = run
	}
	return run
}

// active reports whether the fake runs a torrent.
func (f *fakeRtorrent) active(torrent *rtapi.Torrent) bool {
	switch torrent.State {
	case rtapi.Leeching, rtapi.Seeding:
		return true
	case rtapi.Error:
		return !f.runOf(torrent).idle
	}
	return false
}

// start does what d.start does: nothing for a torrent it has down as started,
// though it may not run, and nothing that shows when it fails.
func (f *fakeRtorrent) start(torrent *rtapi.Torrent) {
	run := f.runOf(torrent)
	run.hashingFailed = false
	if run.started || f.active(torrent) || torrent.State == rtapi.Hashing {
		return
	}
	run.started = true
	gone := f.disk != "" && torrent.Completed > 0 && !f.hasFiles(torrent)
	if run.broken = run.broken || f.missing[torrentFolder(torrent)] || !f.makeFiles(torrent); run.broken {
		return
	}
	if gone {
		torrent.State, torrent.Message = rtapi.Error, "Download registered as completed, but hash check returned unfinished chunks."
		torrent.Completed, torrent.Left, run.started, run.idle = 0, torrent.Size, false, true
		return
	}
	if torrent.Started == 0 {
		if torrent.Started = 1; f.disk != "" {
			torrent.Started = uint64(time.Now().Unix())
		}
	}
	if f.hears > 0 {
		delete(f.halted, torrent.Hash)
		f.begun[torrent.Hash] = time.Now()
	}
	switch {
	case torrent.State == rtapi.Error:
		run.idle = false // its message stays
	case torrent.State == rtapi.Complete:
		torrent.State = rtapi.Seeding
	default:
		torrent.State = rtapi.Leeching
	}
}

// hasFiles reports whether the disk has all files of a torrent, but for padding.
func (f *fakeRtorrent) hasFiles(torrent *rtapi.Torrent) bool {
	return !slices.ContainsFunc(f.files[torrent.Hash], func(file rtapi.File) bool {
		_, err := os.Lstat(filepath.Join(f.onDisk(torrent.Directory), filepath.FromSlash(file.Path)))
		return err != nil && !strings.HasPrefix(file.Path, ".pad/")
	})
}

// makeFiles makes the files of a torrent that the disk lacks, with no more than
// the last of its folders, and reports whether it could.
func (f *fakeRtorrent) makeFiles(torrent *rtapi.Torrent) bool {
	if f.disk == "" {
		return true
	}
	folder := f.onDisk(torrent.Directory)
	if err := os.Mkdir(folder, 0o777); err != nil && !os.IsExist(err) {
		return false
	}
	for _, file := range f.files[torrent.Hash] {
		at := filepath.Join(folder, filepath.FromSlash(file.Path))
		if _, err := os.Lstat(at); err == nil || strings.HasPrefix(file.Path, ".pad/") {
			continue
		}
		if os.MkdirAll(filepath.Dir(at), 0o777) != nil || os.WriteFile(at, make([]byte, file.Size), 0o666) != nil {
			return false
		}
	}
	return true
}

// stop does what d.stop does.
func (f *fakeRtorrent) stop(torrent *rtapi.Torrent) {
	f.runOf(torrent).started = false
	switch torrent.State {
	case rtapi.Leeching:
		torrent.State = rtapi.Stopped
	case rtapi.Seeding:
		torrent.State = rtapi.Complete
	case rtapi.Error:
		f.runOf(torrent).idle = true
	}
}

type fakeCall struct {
	method string
	args   []string
}

func newFakeRtorrent(t *testing.T, torrents ...*rtapi.Torrent) (*fakeRtorrent, *rtapi.Rtorrent) {
	t.Helper()
	fake := &fakeRtorrent{t: t, torrents: torrents, directory: "/downloads", totals: [2]uint64{3 << 30, 5 << 30}, pid: 1234, session: "/session/", listed: make(map[string]int)}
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

// trackerCalls returns the arguments of every call that asked for the trackers
// of one torrent.
func (f *fakeRtorrent) trackerCalls() [][]string { return f.called("t.url", "t.multicall") }

// lists returns the arguments of every call that listed torrents.
func (f *fakeRtorrent) lists() [][]string {
	return f.called("d.multicall2", "d.multicall.filtered")
}

// takeListed returns how many values lists were answered with since the last
// call, by getter.
func (f *fakeRtorrent) takeListed() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	listed := f.listed
	f.listed = make(map[string]int)
	return listed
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
	case v.Array != nil:
		return strings.Join(texts(v.Array), " ")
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
	if f.refuseOnce == method {
		f.refuseOnce = ""
		return xmlrpcFault(-503, "refused"), true
	}
	if f.faults[method] {
		return xmlrpcFault(-503, "refused"), true
	}
	switch method {
	case "system.client_version":
		return xmlrpcString("0.9.8"), false
	case "system.library_version":
		return xmlrpcString(cmp.Or(f.library, "0.13.8")), false
	case "d.multicall2", "d.multicall.filtered":
		if len(args) < 3 || args[1] != "main" {
			f.t.Errorf("%s of %q, not of every torrent", method, args)
			return xmlrpcFault(-503, "bad call"), true
		}
		condition, getters := "", args[2:]
		if method == "d.multicall.filtered" {
			condition, getters = getters[0], getters[1:]
		}
		var rows []string
		for _, torrent := range f.torrents {
			if condition != "" && !f.holds(torrent, condition) {
				continue
			}
			fields := make([]string, len(getters))
			for i, getter := range getters {
				fields[i] = f.field(torrent, strings.TrimSuffix(getter, "="))
				f.listed[getter]++
			}
			rows = append(rows, xmlrpcArray(fields...))
		}
		return xmlrpcArray(rows...), false
	case "execute.raw", "execute.capture_nothrow":
		// The scripts of rtapi's MakeDirectory, with a folder and one to make
		// in it, and of its MoveData, which looks before it moves anything, with
		// the data, two folders, and where the data goes.
		if strings.Contains(args[3], "replace()") || strings.Contains(args[3], `head -c "$size"`) {
			return xmlrpcString(f.changeTorrentFiles(args[5:])), false
		}
		if strings.Contains(args[3], "base64") { // of its Metainfo, with a file to read
			data, ok := f.metainfo[strings.TrimSuffix(path.Base(args[5]), ".torrent")]
			if !ok {
				return xmlrpcString("!cannot read " + args[5]), false
			}
			return xmlrpcString(base64.StdEncoding.EncodeToString(data)), false
		}
		making := method == "execute.raw"
		if len(args) != map[bool]int{true: 7, false: 9}[making] || args[1] != "sh" || args[2] != "-c" || !strings.Contains(args[3], "mkdir") {
			f.t.Errorf("unexpected command %q", args)
			return xmlrpcFault(-503, "bad call"), true
		}
		if making {
			delete(f.missing, path.Join(args[5], args[6]))
			if _, err := os.Stat(f.onDisk(args[5])); f.disk != "" && (err != nil || os.MkdirAll(f.onDisk(path.Join(args[5], args[6])), 0o777) != nil) {
				return xmlrpcFault(-503, "Bad return code."), true
			}
			return xmlrpcInt(0), false
		}
		return xmlrpcString(cmp.Or(f.immovable[args[5]], f.immovable[args[8]], f.inTheWay(args[5], args[7], args[8]))), false
	case "view.size":
		return xmlrpcInt(int64(len(f.torrents))), false
	case "load.start", "load.start_verbose", "load.normal", "load.verbose",
		"load.raw", "load.raw_start", "load.raw_verbose", "load.raw_start_verbose":
		if f.load != nil {
			if torrent := f.load(body); torrent != nil {
				f.torrents = append(f.torrents, torrent)
				starts := strings.Contains(method, "start")
				if torrent.State == "" || starts && f.missing[torrentFolder(torrent)] {
					torrent.State = rtapi.Stopped
					if starts {
						f.start(torrent)
					}
				}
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
	case "session.path":
		return xmlrpcString(f.session), false
	case "system.time_seconds":
		now := time.Now
		if f.clock != nil {
			now = f.clock
		}
		return xmlrpcInt(now().Unix()), false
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
	hash, place, _ := strings.Cut(args[0], ":")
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
	case "t.url", "t.is_enabled.set":
		trackers := slices.Clone(f.trackersOf(torrent))
		index, err := strconv.Atoi(strings.TrimPrefix(place, "t"))
		if err != nil || index >= len(trackers) {
			return xmlrpcFault(-501, "Invalid index."), true
		}
		if method == "t.url" {
			return xmlrpcString(trackers[index].Address), false
		}
		trackers[index].Enabled = args[1] == "1"
		f.setTrackers(torrent, trackers)
		return xmlrpcInt(0), false
	case "d.tracker.insert":
		group, _ := strconv.Atoi(args[1])
		trackers := slices.Clone(f.trackersOf(torrent))
		at := len(trackers)
		for at > 0 && trackers[at-1].Group > group {
			at--
		}
		f.setTrackers(torrent, slices.Insert(trackers, at, rtapi.Tracker{Address: args[2], Enabled: true, Group: group}))
		return xmlrpcInt(0), false
	case "branch":
		if directory, ok := strings.CutPrefix(args[1], "d.directory_base.set="); ok {
			return f.move(torrent, f.words(torrent, directory)[0], args)
		}
		if script, ok := strings.CutPrefix(args[1], "execute.raw_nothrow="); ok {
			words := f.words(torrent, script)
			if !f.hasMoved(words[4], words[5]) {
				old, _ := strings.CutPrefix(args[2], "d.directory_base.set=")
				torrent.Directory = f.words(torrent, old)[0]
			}
			return xmlrpcInt(0), false
		}
		// Conditions, each with the commands it is for, up to the first that holds.
		for i := 1; i+1 < len(args); i += 2 {
			if !f.holds(torrent, args[i]) {
				continue
			}
			for _, command := range strings.Fields(args[i+1]) {
				if value, fault := f.call(strings.TrimSuffix(command, "="), args[:1], body); fault {
					return value, true
				}
			}
			break
		}
		return xmlrpcInt(0), false
	case "d.start":
		f.start(torrent)
		f.opened(torrent)
		return xmlrpcInt(0), false
	case "d.open":
		f.opened(torrent)
		return xmlrpcInt(0), false
	case "d.save_resume":
		return xmlrpcInt(0), false
	case "d.directory_base.set":
		if f.active(torrent) && !f.faults["d.stop"] {
			f.t.Errorf("%s runs while its directory changes", torrent.Name)
		}
		if f.protected[args[1]] {
			return xmlrpcFault(-503, "Download directory is protected: '"+args[1]+"'."), true
		}
		f.letGo(torrent)
		torrent.Directory = args[1]
		return xmlrpcInt(0), false
	case "d.stop":
		if f.tells && f.active(torrent) {
			f.told[torrent.Hash] = 0
		}
		if f.hears > 0 && f.active(torrent) {
			f.halted[torrent.Hash] = time.Now()
		}
		f.stop(torrent)
		return xmlrpcInt(0), false
	case "d.close":
		f.runOf(torrent).broken = false
		return xmlrpcInt(0), false
	case "d.check_hash":
		if f.disk != "" { // where there is data to check
			f.runOf(torrent).started = f.runOf(torrent).started || f.active(torrent)
			torrent.State = rtapi.Hashing
		}
		return xmlrpcInt(0), false
	case "d.tracker_announce":
		if f.tracker != nil && f.active(torrent) {
			f.announce(torrent)
		}
		return xmlrpcInt(0), false
	case "d.erase":
		if told, stopped := f.told[torrent.Hash]; f.tells && (f.active(torrent) || stopped && told < 2) {
			f.untold = append(f.untold, torrent.Name)
		}
		f.letGo(torrent)
		f.torrents = append(f.torrents[:index:index], f.torrents[index+1:]...)
		return xmlrpcInt(0), false
	case "t.multicall":
		// The latest event a tracker was told of is that the torrent started, or
		// that it stopped, which takes a while.
		event, trackers := int64(2), f.trackersOf(torrent)
		if f.tells {
			told, stopped := f.told[torrent.Hash]
			if stopped {
				f.told[torrent.Hash] = told + 1
				event = 3
			}
			trackers = []rtapi.Tracker{{Enabled: true, Answers: 5, Busy: stopped && told == 0}}
		}
		if f.hears > 0 {
			trackers = f.listening(torrent)
			if _, stopped := f.halted[torrent.Hash]; stopped {
				event = 3
			}
		}
		return trackerTable(args[2:], trackers, event), false
	case "d.free_diskspace":
		// rTorrent knows where a torrent's data is only once it opens the
		// torrent; those that run or are checked are open, and the rest here
		// are not.
		if !f.active(torrent) && torrent.State != rtapi.Hashing {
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

// trackersOf are a torrent's trackers: its Tracker, and more when it has more.
func (f *fakeRtorrent) trackersOf(torrent *rtapi.Torrent) []rtapi.Tracker {
	if trackers, ok := f.trackers[torrent.Hash]; ok || torrent.Tracker == nil {
		return trackers
	}
	trackers := []rtapi.Tracker{{Address: torrent.Tracker.String(), Enabled: true}}
	for i := 1; i < torrent.TrackerCount; i++ {
		trackers = append(trackers, rtapi.Tracker{Address: fmt.Sprintf("udp://another%d.invalid:80", i), Enabled: true, Group: i})
	}
	return trackers
}

// listening are a torrent's trackers for f.hears. Those it began with answered
// it once, unless they never do.
func (f *fakeRtorrent) listening(torrent *rtapi.Torrent) []rtapi.Tracker {
	trackers := slices.Clone(f.trackersOf(torrent))
	_, changed := f.trackers[torrent.Hash]
	for i := range trackers {
		if refusal, answers := f.tracker(trackerHost(trackers[i].URL()), torrent); answers && refusal == "" && !changed {
			trackers[i].Answers = 1
		}
		trackers[i].Busy = trackers[i].Answers > 0 && time.Since(f.halted[torrent.Hash]) < f.hears
	}
	return trackers
}

// letGo notes a torrent whose files are closed, as rTorrent does to move or
// remove it, before a tracker heard that it stopped.
func (f *fakeRtorrent) letGo(torrent *rtapi.Torrent) {
	if f.hears > 0 && time.Since(f.begun[torrent.Hash]) > 10*time.Second && slices.ContainsFunc(f.listening(torrent), func(tracker rtapi.Tracker) bool {
		return tracker.Enabled && tracker.Answers > 0 && (tracker.Busy || f.active(torrent))
	}) {
		f.untold = append(f.untold, torrent.Name)
	}
}

func (f *fakeRtorrent) setTrackers(torrent *rtapi.Torrent, trackers []rtapi.Tracker) {
	if f.trackers == nil {
		f.trackers = make(map[string][]rtapi.Tracker)
	}
	f.trackers[torrent.Hash] = trackers
}

// usesTrackers are the addresses of a torrent's trackers that are enabled.
func (f *fakeRtorrent) usesTrackers(torrent *rtapi.Torrent) string {
	var used []string
	for _, tracker := range f.trackersOf(torrent) {
		if tracker.Enabled {
			used = append(used, tracker.Address)
		}
	}
	return strings.Join(used, " ")
}

// announce has the first tracker of a torrent that is enabled answer it.
func (f *fakeRtorrent) announce(torrent *rtapi.Torrent) {
	trackers := slices.Clone(f.trackersOf(torrent))
	i := slices.IndexFunc(trackers, func(tracker rtapi.Tracker) bool { return tracker.Enabled })
	if i < 0 {
		return
	}
	now := time.Now
	if f.clock != nil {
		now = f.clock
	}
	refusal, answers := f.tracker(trackerHost(trackers[i].URL()), torrent)
	switch seconds := uint64(now().Unix()); {
	case !answers:
		return // rtapi waits a while for one that is busy, which its own tests see to
	case refusal != "":
		trackers[i].Failures++
		trackers[i].Failed = seconds
		torrent.State, torrent.Message = rtapi.Error, `Tracker: [Failure reason "`+refusal+`"]`
		if strings.HasPrefix(refusal, "[") {
			torrent.Message = "Tracker: " + refusal
		}
	default:
		trackers[i].Answers++
		trackers[i].Failures, trackers[i].Answered = 0, seconds
		if torrent.State == rtapi.Error {
			torrent.State, torrent.Message = rtapi.Leeching, ""
			if torrent.Size > 0 && torrent.Completed >= torrent.Size {
				torrent.State = rtapi.Seeding
			}
		}
	}
	f.setTrackers(torrent, trackers)
}

// trackerTable answers a t.multicall, each getter by its name.
func trackerTable(getters []string, trackers []rtapi.Tracker, event int64) string {
	rows := make([]string, len(trackers))
	for i, tracker := range trackers {
		kind := int64(1)
		if strings.HasPrefix(tracker.Address, "dht://") {
			kind = 3
		}
		values := map[string]int64{
			"t.is_enabled": bit(tracker.Enabled), "t.type": kind, "t.group": int64(tracker.Group), "t.is_busy": bit(tracker.Busy), "t.latest_event": event,
			"t.success_counter": int64(tracker.Answers), "t.failed_counter": int64(tracker.Failures), "t.success_time_last": int64(tracker.Answered),
			"t.failed_time_last": int64(tracker.Failed), "t.activity_time_next": int64(tracker.Next), "t.latest_sum_peers": int64(tracker.Peers),
			"t.scrape_time_last": int64(tracker.Scraped), "t.scrape_complete": int64(tracker.Seeders), "t.scrape_incomplete": int64(tracker.Leechers),
		}
		row := make([]string, len(getters))
		for j, getter := range getters {
			if getter = strings.TrimSuffix(getter, "="); getter == "t.url" {
				row[j] = xmlrpcString(tracker.Address)
			} else if value, ok := values[getter]; ok {
				row[j] = xmlrpcInt(value)
			} else {
				row[j] = xmlrpcString("there is no " + getter)
			}
		}
		rows[i] = xmlrpcArray(row...)
	}
	return xmlrpcArray(rows...)
}

// torrentFile is the .torrent file that rTorrent keeps of a torrent, in which it
// has the trackers as they were at first.
func (f *fakeRtorrent) torrentFile(name string) []byte {
	hash := strings.TrimSuffix(name, ".torrent")
	if data, ok := f.metainfo[hash]; ok {
		return data
	}
	for _, torrent := range f.torrents {
		if torrent.Hash == hash && torrent.Tracker != nil {
			address := torrent.Tracker.String()
			return fmt.Appendf(nil, "d8:announce%d:%s4:infod4:name%d:%see", len(address), address, len(torrent.Name), torrent.Name)
		}
	}
	return nil
}

// changeTorrentFiles does what the two scripts of rtapi's ReplaceTrackers do, of
// which one reads what files begin with, and the other changes that. Both take
// the folder first.
func (f *fakeRtorrent) changeTorrentFiles(arguments []string) string {
	var lines strings.Builder
	if arguments[0] != f.session {
		f.t.Errorf("the session is not in %s", arguments[0])
	}
	if size, err := strconv.Atoi(arguments[1]); err == nil {
		for _, name := range arguments[2:] {
			data := f.torrentFile(name)
			lines.WriteString(base64.StdEncoding.EncodeToString(data[:min(size, len(data))]) + "\n")
		}
		return lines.String()
	}
	for change := range slices.Chunk(arguments[1:], 4) {
		length, err := strconv.Atoi(change[1])
		head, decodeErr := base64.StdEncoding.DecodeString(change[2])
		data := f.torrentFile(change[0])
		if err != nil || decodeErr != nil || !strings.HasPrefix(string(data[length:]), "4:info") || change[3] != strconv.Itoa(len(head)) {
			f.t.Errorf("a .torrent file changes by %q", change)
			continue
		}
		if f.metainfo == nil {
			f.metainfo = make(map[string][]byte)
		}
		if f.immovable[change[0]] == "" {
			f.metainfo[strings.TrimSuffix(change[0], ".torrent")] = slices.Concat(head, data[length:])
		}
		lines.WriteString(f.immovable[change[0]] + "\n")
	}
	return lines.String()
}

// opened notes where a torrent's data is as rTorrent does when it opens the
// torrent, once that moved.
func (f *fakeRtorrent) opened(torrent *rtapi.Torrent) {
	if len(f.moved) > 0 && torrent.Path != "" {
		torrent.Path = filepath.ToSlash(dataPath(torrent))
	}
}

// move does what the part of rtapi's MoveData for one torrent does: it sets the
// torrent's directory, and moves its data unless that has moved already.
func (f *fakeRtorrent) move(torrent *rtapi.Torrent, directory string, args []string) (string, bool) {
	if f.active(torrent) && !f.faults["d.stop"] {
		f.t.Errorf("%s runs while its data moves", torrent.Name)
	}
	if f.protected[directory] {
		return xmlrpcFault(-503, "Download directory is protected: '"+directory+"'."), true
	}
	f.letGo(torrent)
	torrent.Directory = directory
	script, _ := strings.CutPrefix(args[3], "execute.raw=")
	words := f.words(torrent, script)
	if from, to := words[4], words[5]; !f.hasMoved(from, to) {
		if f.faults["mv"] || f.disk != "" && (f.inTheWay(from, path.Dir(to), to) != "" || os.Rename(f.onDisk(from), f.onDisk(to)) != nil) {
			return xmlrpcFault(-503, "Bad return code."), true
		}
		f.moved = append(f.moved, from+" -> "+to)
	}
	return xmlrpcInt(0), false
}

// onDisk is where this machine has a path of the fake's.
func (f *fakeRtorrent) onDisk(remote string) string {
	return filepath.Join(f.disk, filepath.FromSlash(strings.TrimPrefix(remote, "/downloads")))
}

// inTheWay says why data cannot move on the disk, and makes the folder it goes
// to when it can.
func (f *fakeRtorrent) inTheWay(from, folder, to string) string {
	if f.disk == "" {
		return ""
	}
	if _, err := os.Lstat(f.onDisk(to)); err == nil {
		return "there is something at " + to + " already"
	}
	found := false
	filepath.WalkDir(f.onDisk(from), func(_ string, entry os.DirEntry, err error) error {
		found = found || err == nil && entry.Type().IsRegular()
		return nil
	})
	if !found {
		return "there is no data at " + from
	}
	if err := os.MkdirAll(f.onDisk(folder), 0o777); err != nil {
		return "rTorrent cannot make the folder " + folder
	}
	return ""
}

// hasMoved reports whether data is where it was to move.
func (f *fakeRtorrent) hasMoved(from, to string) bool {
	if f.disk == "" {
		return slices.Contains(f.moved, from+" -> "+to)
	}
	_, before := os.Lstat(f.onDisk(from))
	_, after := os.Lstat(f.onDisk(to))
	return before != nil && after == nil
}

// words are a command's arguments that are all text.
func (f *fakeRtorrent) words(torrent *rtapi.Torrent, text string) []string {
	var words []string
	for _, argument := range f.arguments(torrent, text) {
		words = append(words, argument.(string))
	}
	return words
}

// field renders what a d.* getter, or a multicall nested in a list, returns
// for a torrent.
func (f *fakeRtorrent) field(torrent *rtapi.Torrent, name string) string {
	switch name {
	case "p.multicall=,p.is_incoming":
		peers := make([]string, len(f.peers[torrent.Hash]))
		for i, incoming := range f.peers[torrent.Hash] {
			peers[i] = xmlrpcArray(xmlrpcValue(bit(incoming)))
		}
		return xmlrpcArray(peers...)
	}
	if getters, ok := strings.CutPrefix(name, "t.multicall=,"); ok {
		return trackerTable(strings.Split(getters, ","), f.trackersOf(torrent), 0)
	}
	value, ok := f.value(torrent, name)
	if !ok {
		f.t.Errorf("unexpected torrent field %s", name)
	}
	return xmlrpcValue(value)
}

func bit(on bool) int64 {
	if on {
		return 1
	}
	return 0
}

// value is what a d.* getter returns for a torrent, an int64 or a string.
// States are the flags rtapi derives them from.
func (f *fakeRtorrent) value(torrent *rtapi.Torrent, name string) (value any, ok bool) {
	state := torrent.State
	switch name {
	case "d.name":
		value = torrent.Name
	case "d.hash":
		value = torrent.Hash
	case "d.down.rate":
		value = int64(torrent.DownRate)
	case "d.up.rate":
		value = int64(torrent.UpRate)
	case "d.size_bytes":
		value = int64(torrent.Size)
	case "d.completed_bytes":
		value = int64(torrent.Completed)
	case "d.ratio":
		value = int64(torrent.Ratio * 1000)
	case "d.up.total":
		value = int64(torrent.UpTotal)
	case "d.load_date":
		value = int64(torrent.Age)
	case "d.message":
		value = torrent.Message
	case "d.base_path":
		value = torrent.Path
	case "d.is_active":
		value = bit(f.active(torrent))
	case "d.state":
		value = bit(f.active(torrent) || f.runOf(torrent).started)
	case "d.hashing_failed":
		value = bit(f.runOf(torrent).hashingFailed)
	case "d.complete":
		value = bit(state == rtapi.Seeding || state == rtapi.Complete)
	case "d.hashing":
		value = bit(state == rtapi.Hashing)
	case "d.custom1":
		value = torrent.Label
	case "d.directory":
		value = torrent.Directory
	case "d.is_multi_file":
		value = bit(torrent.MultiFile)
	case "d.timestamp.finished":
		value = int64(torrent.Finished)
	case "d.timestamp.started":
		value = int64(torrent.Started)
	case "d.is_private":
		value = bit(torrent.Private)
	case "d.tracker_size":
		value = int64(torrent.TrackerCount)
		if trackers, ok := f.trackers[torrent.Hash]; ok {
			value = int64(len(trackers))
		}
	case "d.down.total":
		value = int64(f.downTotal[torrent.Hash])
	case "d.chunk_size":
		value = int64(1)
	case "d.wanted_chunks":
		// With chunks of a byte, what is left: all that is missing, unless the
		// torrent says that files are skipped.
		switch {
		case torrent.Partial || state == rtapi.Seeding || state == rtapi.Complete:
			value = int64(0)
		case torrent.Left > 0:
			value = int64(torrent.Left)
		default:
			value = int64(max(torrent.Size-min(torrent.Completed, torrent.Size), 1))
		}
	case "d.peers_connected":
		value = int64(max(torrent.Peers, len(f.peers[torrent.Hash])))
	case "d.peers_complete":
		value = int64(torrent.Seeds)
	default:
		return "", false
	}
	return value, true
}

// holds evaluates a condition for a torrent as rTorrent does for
// d.multicall.filtered: a command, which holds when it gives a number other
// than 0, or any text.
func (f *fakeRtorrent) holds(torrent *rtapi.Torrent, condition string) bool {
	return truth(f.run(torrent, condition))
}

func truth(value any) bool {
	if text, ok := value.(string); ok {
		return text != ""
	}
	return value != int64(0)
}

// run evaluates a command for a torrent: a getter, or one of the commands that
// conditions are made of.
func (f *fakeRtorrent) run(torrent *rtapi.Torrent, command string) any {
	name, text, _ := strings.Cut(command, "=")
	if value, ok := f.value(torrent, name); ok && text == "" {
		return value
	}
	arguments := f.arguments(torrent, text)
	evaluate := func(i int) any {
		if text, ok := arguments[i].(string); ok {
			return f.run(torrent, text)
		}
		return arguments[i]
	}
	switch {
	case name == "and" || name == "or":
		for i := range arguments {
			if truth(evaluate(i)) == (name == "or") {
				return bit(name == "or")
			}
		}
		return bit(name == "and")
	case name == "not" && len(arguments) == 1:
		return bit(!truth(arguments[0])) // evaluated already if it began with $
	case name == "greater" && len(arguments) == 2:
		return bit(evaluate(0).(int64) > evaluate(1).(int64))
	case name == "value" && len(arguments) == 1:
		if number, err := strconv.ParseInt(arguments[0].(string), 10, 64); err == nil {
			return number
		}
	}
	f.t.Errorf("unexpected condition %q", command)
	return int64(0)
}

// arguments splits what follows a command's = at commas, except in quotes and
// after a backslash, as rTorrent does, and evaluates those that begin with $.
func (f *fakeRtorrent) arguments(torrent *rtapi.Torrent, text string) []any {
	if inner, ok := strings.CutPrefix(text, "{"); ok {
		text = strings.TrimSuffix(inner, "}")
	}
	var arguments []any
	var argument strings.Builder
	flush := func() {
		if command, ok := strings.CutPrefix(argument.String(), "$"); ok {
			arguments = append(arguments, f.run(torrent, command))
		} else {
			arguments = append(arguments, argument.String())
		}
		argument.Reset()
	}
	quoted := false
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c == '\\' && quoted && i+1 < len(text):
			i++
			argument.WriteByte(text[i])
		case c == '"':
			quoted = !quoted
		case c == ',' && !quoted:
			flush()
		default:
			argument.WriteByte(c)
		}
	}
	flush()
	return arguments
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

// xmlrpcValue renders an int64 or a string.
func xmlrpcValue(value any) string {
	if text, ok := value.(string); ok {
		return xmlrpcString(text)
	}
	return xmlrpcInt(value.(int64))
}
