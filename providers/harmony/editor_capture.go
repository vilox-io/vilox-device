package harmony

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/vilox-io/vilox-device/contracts"
	"github.com/vilox-io/vilox-device/providers"
	"github.com/vilox-io/vilox-device/proxyroute"
)

const editorLayoutLimit = 8 << 20
const (
	editorDevicePortFirst = 41000
	editorDevicePortLast  = 50999
)

type harmonyBootstrap struct {
	providers.NativeBootstrap
	EditorPort int `json:"editorPort"`
}
type editorCaptureService struct {
	lastClearLayout time.Time // guarded by Provider.editorMu
	server          *http.Server
	cancel          context.CancelFunc
	lane            sync.Mutex
	device          contracts.Device
	preparationID   string
	route           harmonyReverseRoute

	// A preparation and WLAN republish hold this lock while publishing
	// resources. Removal detaches this exact service before releasing them.
	mu              sync.Mutex
	closed          bool
	editorPublished bool
	bridge          *uiTestBridge
	material        string
	launcher        string
	runnerPort      int
}
type editorCaptureRequest struct {
	PreparationID string              `json:"preparationId"`
	DeviceID      string              `json:"deviceId"`
	RemainingMs   int64               `json:"remainingMs"`
	Text          *string             `json:"text,omitempty"`
	Launch        *editorLaunchTarget `json:"launch,omitempty"`
}
type editorLaunchTarget struct {
	App         string            `json:"app"`
	AbilityName string            `json:"abilityName,omitempty"`
	Arguments   map[string]string `json:"arguments,omitempty"`
}
type editorCaptureDiagnostic struct {
	Stage    string `json:"stage"`
	ExitCode *int   `json:"exitCode,omitempty"`
	Bytes    *int64 `json:"bytes,omitempty"`
}
type editorCaptureReply struct {
	PreparationID string                   `json:"preparationId"`
	DeviceID      string                   `json:"deviceId"`
	Settled       bool                     `json:"settled"`
	Layout        json.RawMessage          `json:"editorLayout,omitempty"`
	AbilityList   *string                  `json:"abilityList,omitempty"`
	Failure       *editorCaptureDiagnostic `json:"editorFailure,omitempty"`
}
type editorCarrier struct {
	hostAddress string
	harmonyReverseRoute
}

func (p *Provider) editorForward(r contracts.PreparationRecord) (editorCarrier, error) {
	host := providers.BindingInt(r, "harmonyEditorHostPort")
	remote := providers.BindingInt(r, "harmonyEditorDevicePort")
	if !uiTestPreparationID.MatchString(r.PreparationID) || host < 1024 || host > 65535 || remote < editorDevicePortFirst || remote > editorDevicePortLast {
		return editorCarrier{}, errors.New("HARMONY_EDITOR_BINDING_INVALID")
	}
	if err := validateDeviceIdentity(r.BaseDevice); err != nil {
		return editorCarrier{}, err
	}
	return editorCarrier{
		hostAddress: "127.0.0.1:" + strconv.Itoa(host),
		harmonyReverseRoute: harmonyReverseRoute{
			target: r.BaseDevice.DebugTarget, deviceNode: "tcp:" + strconv.Itoa(remote), hostNode: "tcp:" + strconv.Itoa(host),
		},
	}, nil
}

func (p *Provider) editorPorts(ctx context.Context, d contracts.Device) (map[int]bool, error) {
	raw, err := p.shell(ctx, d, []string{"cat", "/proc/net/tcp", "/proc/net/tcp6"})
	if err != nil {
		return nil, err
	}
	return proxyroute.TCPPorts(raw)
}

func (p *Provider) previousEditor(deviceID, preparationID string) *editorCaptureService {
	p.editorMu.Lock()
	defer p.editorMu.Unlock()
	for _, service := range p.editorServices {
		if service.device.DeviceID == deviceID && service.preparationID != preparationID {
			return service
		}
	}
	return nil
}

func (p *Provider) reservePreviousEditor(ctx context.Context, r contracts.PreparationRecord, ports map[int]bool, rows []proxyroute.Mapping) error {
	old := p.previousEditor(r.DeviceID, r.PreparationID)
	if old == nil || old.route.target != r.BaseDevice.DebugTarget {
		return nil
	}
	old.mu.Lock()
	defer old.mu.Unlock()
	if old.closed {
		return nil
	}
	// Check before publishing the new routes. A fresh forward would point
	// at the new simulator, even when there is no old daemon left to close.
	if r.BaseDevice.Kind == "simulator" && r.BaseDevice.PlatformIdentityRef == old.device.PlatformIdentityRef {
		gone, err := p.simulatorBridgeGone(ctx, old, ports, rows)
		if err != nil {
			return err
		}
		if gone {
			old.bridge = nil
		}
	}
	// Even if HDC dropped the reverse, its old owner still checks that
	// endpoint at Bind. Give the replacement a distinct device port.
	port, _ := strconv.Atoi(strings.TrimPrefix(old.route.deviceNode, "tcp:"))
	ports[port] = true
	return nil
}

func (p *Provider) configureEditor(ctx context.Context, r contracts.PreparationRecord, bootstrap providers.NativeBootstrap) (map[string]any, error) {
	host, err := providers.FreePort()
	if err != nil {
		return nil, err
	}
	ports, err := p.editorPorts(ctx, r.BaseDevice)
	if err != nil {
		return nil, err
	}
	rows, err := p.proxyInventory(ctx, r.BaseDevice.DebugTarget)
	if err != nil {
		return nil, err
	}
	if err := p.reservePreviousEditor(ctx, r, ports, rows); err != nil {
		return nil, err
	}
	hostNode := "tcp:" + strconv.Itoa(host)
	for _, row := range rows {
		// Exclude both device listeners and ambiguous endpoint pairs.
		if (row.Direction != "reverse" || row.Target != r.BaseDevice.DebugTarget) && row.Second != hostNode {
			continue
		}
		if port, ok := strings.CutPrefix(row.First, "tcp:"); ok {
			n, _ := strconv.Atoi(port) // HDCInventory already validated the port.
			ports[n] = true
		}
	}
	devicePort := 0
	for candidate := editorDevicePortFirst; candidate <= editorDevicePortLast; candidate++ {
		if !ports[candidate] {
			devicePort = candidate
			break
		}
	}
	if devicePort == 0 {
		return nil, errors.New("HARMONY_EDITOR_DEVICE_PORT_EXHAUSTED")
	}
	value := harmonyBootstrap{NativeBootstrap: bootstrap, EditorPort: devicePort}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	dir := providers.PreparationDir(p.Registry, r)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "connection.json"), raw, 0600); err != nil {
		return nil, err
	}
	return map[string]any{"harmonyEditorHostPort": host, "harmonyEditorDevicePort": devicePort}, nil
}

func (p *Provider) startEditorService(r contracts.PreparationRecord) error {
	route, err := p.editorForward(r)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", route.hostAddress)
	if err != nil {
		return err
	}
	lifetime, cancel := context.WithCancel(context.Background())
	service := &editorCaptureService{device: r.BaseDevice, preparationID: r.PreparationID, route: route.harmonyReverseRoute, cancel: cancel}
	service.server = &http.Server{ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second,
		BaseContext: func(net.Listener) context.Context { return lifetime },
		Handler:     http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) { p.serveEditorCapture(service, r, w, request) })}
	p.editorMu.Lock()
	defer p.editorMu.Unlock()
	if p.editorServices == nil {
		p.editorServices = map[string]*editorCaptureService{}
	}
	if p.editorServices[r.PreparationID] != nil {
		cancel()
		return errors.Join(errors.New("HARMONY_EDITOR_ALREADY_RUNNING"), listener.Close())
	}
	p.editorServices[r.PreparationID] = service
	go func() { _ = service.server.Serve(listener) }()
	return nil
}

func (p *Provider) serveEditorCapture(service *editorCaptureService, r contracts.PreparationRecord, w http.ResponseWriter, request *http.Request) {
	editorRoute := "/" + r.PreparationID + "/editor-"
	input := request.URL.Path == editorRoute+"text"
	abilityList := request.URL.Path == "/"+r.PreparationID+"/ability-list"
	abilityStart := request.URL.Path == "/"+r.PreparationID+"/ability-start"
	if request.Method != http.MethodPost || (!input && !abilityList && !abilityStart && request.URL.Path != editorRoute+"layout") || request.URL.RawQuery != "" {
		http.NotFound(w, request)
		return
	}
	var in editorCaptureRequest
	readLimit := int64(4096)
	if input {
		readLimit += 6 * 16384
	} else if abilityStart {
		readLimit = 1 << 20
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, request.Body, readLimit))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&in) != nil || decoder.Decode(new(any)) != io.EOF || in.PreparationID != r.PreparationID || in.DeviceID != r.DeviceID ||
		in.RemainingMs < 1 || in.RemainingMs > 2147483647 || (in.Text != nil) != input ||
		(in.Launch != nil) != abilityStart || (abilityStart && in.Launch.App == "") ||
		(input && (*in.Text == "" || strings.ContainsRune(*in.Text, 0) || utf8.RuneCountInString(*in.Text) > 16384)) {
		http.Error(w, "invalid editor request", http.StatusBadRequest)
		return
	}
	// The App's one SDK lane dispatches a single read. Reject overlap rather than
	// queueing it beyond its owning operation deadline.
	if !service.lane.TryLock() {
		http.Error(w, "editor source busy", http.StatusConflict)
		return
	}
	defer service.lane.Unlock()
	ctx, cancel := context.WithTimeout(request.Context(), time.Duration(in.RemainingMs)*time.Millisecond)
	defer cancel()
	deadline, _ := ctx.Deadline()
	_ = http.NewResponseController(w).SetWriteDeadline(deadline)
	var result editorCaptureReply
	if abilityList {
		result = p.readAbilityList(ctx, r)
	} else if abilityStart {
		result = p.startAbility(ctx, r, *in.Launch)
	} else if input {
		result = p.typeEditorText(ctx, r, *in.Text)
	} else {
		result = p.captureEditorLayout(ctx, r)
		var clearAt time.Time
		if len(result.Layout) > 0 && !containsDialogMarker(result.Layout) {
			clearAt = time.Now()
		}
		p.editorMu.Lock()
		service.lastClearLayout = clearAt
		p.editorMu.Unlock()
	}
	if failure := result.Failure; failure != nil {
		// The device log may have stopped before this reply reaches the editor.
		// Only record the bounded stage and outcome, never the request or shell output.
		slog.WarnContext(ctx, "Harmony editor operation failed", "deviceId", r.DeviceID,
			"stage", failure.Stage, "settled", result.Settled)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(result)
}

// Editor inventories include other windows. A marker only requests a fresh
// screen-space check. Never tap using window-local editor coordinates.
func containsDialogMarker(layout []byte) bool {
	for _, dialog := range providers.SystemDialogs("harmony") {
		for _, marker := range dialog.Markers() {
			if bytes.Contains(layout, []byte(marker)) {
				return true
			}
		}
	}
	return false
}

func (p *Provider) typeEditorText(ctx context.Context, r contracts.PreparationRecord, text string) editorCaptureReply {
	reply := editorCaptureReply{PreparationID: r.PreparationID, DeviceID: r.DeviceID}
	output, err := p.runShellScript(ctx, r.BaseDevice, "/system/bin/uitest uiInput text "+word(text))
	switch {
	case err != nil:
		reply.Failure = &editorCaptureDiagnostic{Stage: "input"}
	case strings.TrimSpace(string(output)) != "No Error":
		reply.Settled = true
		reply.Failure = &editorCaptureDiagnostic{Stage: "input"}
	default:
		reply.Settled = true
	}
	return reply
}

// The delegated shell can stop returning results when a WLAN save interrupts
// aa test. Read the PAGE records through the current HDC connection.
func (p *Provider) readAbilityList(ctx context.Context, r contracts.PreparationRecord) editorCaptureReply {
	reply := editorCaptureReply{PreparationID: r.PreparationID, DeviceID: r.DeviceID}
	output, err := p.runShellScript(ctx, r.BaseDevice, "aa dump -l")
	if err != nil {
		reply.Failure = &editorCaptureDiagnostic{Stage: "dump"}
		return reply
	}
	text := string(output)
	reply.AbilityList = &text
	reply.Settled = true
	return reply
}

// The runner retains the action until this single HDC command returns.
// A missing receipt leaves the effect unknown, even after the timeout.
func (p *Provider) startAbility(ctx context.Context, r contracts.PreparationRecord, target editorLaunchTarget) editorCaptureReply {
	reply := editorCaptureReply{PreparationID: r.PreparationID, DeviceID: r.DeviceID}
	shell, err := abilityStartCommand(target.App, target.AbilityName, target.Arguments)
	if err != nil {
		reply.Settled = true
		reply.Failure = &editorCaptureDiagnostic{Stage: "launch"}
		return reply
	}
	output, err := p.runShellScript(ctx, r.BaseDevice, shell)
	if launchResult(output, err) != nil {
		reply.Settled = err == nil && strings.HasPrefix(string(output), "error: failed to start ability.\n")
		reply.Failure = &editorCaptureDiagnostic{Stage: "launch"}
		return reply
	}
	reply.Settled = true
	return reply
}

// UiTest can return after creating an empty file, before its writer publishes
// the JSON. Wait on the device for that single write, without repeating the dump.
const waitForLayoutFile = `if [ ! -s "$file" ]; then
    timeout 1 /bin/sh -c 'while [ ! -s "$1" ]; do sleep 0.01 || exit $?; done' sh "$file"
fi`

func (p *Provider) captureEditorLayout(ctx context.Context, r contracts.PreparationRecord) (reply editorCaptureReply) {
	reply = editorCaptureReply{PreparationID: r.PreparationID, DeviceID: r.DeviceID}
	stage := "request_identity"
	defer func() {
		if reply.Layout == nil && reply.Failure == nil {
			reply.Failure = &editorCaptureDiagnostic{Stage: stage}
		}
	}()
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		reply.Settled = true
		stage = "request_identity"
		return
	}
	if !uiTestPreparationID.MatchString(r.PreparationID) {
		reply.Settled = true
		return
	}
	release, err := p.acquireLayoutDump(ctx, r.BaseDevice)
	if err != nil {
		reply.Settled = true
		stage = "dump"
		return
	}
	defer release()
	remote := "/data/local/tmp/vilox-editor-" + r.PreparationID + "-" + hex.EncodeToString(nonce)
	// The writer and the receiver each leave once. Whichever finishes last
	// removes the layout. Cancellation can end HDC before the writer exits.
	leave := editorLayoutLeave(remote)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if _, err := p.runShellScript(cleanup, r.BaseDevice, leave); err != nil {
			reply.Settled = false
			reply.Layout = nil
			if reply.Failure == nil {
				stage = "remove"
			}
		}
	}()
	script := "set -eu\numask 077\nmkdir " + word(remote) + "\n" +
		"trap " + word(leave) + " EXIT\ntrap 'exit 1' HUP INT TERM\n" +
		"file=" + word(remote+"/layout.json") + "\n" +
		"code=0\n/system/bin/uitest dumpLayout -i -p \"$file\" >/dev/null 2>&1 || code=$?\n" +
		"if [ \"$code\" -eq 0 ]; then\n" + waitForLayoutFile + " || code=$?\nfi\n" +
		"printf '%s\\n' \"$code\"\n"
	stage = "dump"
	output, err := p.runShellScript(ctx, r.BaseDevice, script)
	if err != nil {
		return
	}
	reply.Settled = true
	stage = "exit"
	status, err := parseEditorJobExit(output)
	if err != nil {
		return
	}
	if status != 0 {
		reply.Failure = &editorCaptureDiagnostic{Stage: "dump", ExitCode: &status}
		return
	}
	stage = "read"
	// HDC's shell text channel can retain a `cat` child after the remote file
	// has reached EOF, which blocks every later editor read. Use HDC's bounded
	// file transport for the completed shell-owned file instead.
	layout, err := p.readLayoutFile(ctx, r.BaseDevice, remote+"/layout.json")
	if err != nil {
		return
	}
	size := int64(len(layout))
	var windows []json.RawMessage
	if size < 2 || json.Unmarshal(layout, &windows) != nil || windows == nil {
		stage = "parse"
		reply.Failure = &editorCaptureDiagnostic{Stage: stage, Bytes: &size}
		return
	}
	reply.Layout = layout
	return
}

func (p *Provider) readLayoutFile(ctx context.Context, d contracts.Device, remote string) ([]byte, error) {
	local, err := os.CreateTemp("", "vilox-harmony-layout-*")
	if err != nil {
		return nil, err
	}
	path := local.Name()
	timeout := time.Minute
	if deadline, ok := ctx.Deadline(); ok {
		timeout = time.Until(deadline)
	}
	if err = local.Close(); err == nil {
		_, err = providers.Run(ctx, providers.Command{
			Tool:    p.Tool,
			Args:    []string{"-t", d.DebugTarget, "file", "recv", remote, path},
			Timeout: timeout,
		})
	}
	defer os.Remove(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() < 2 || info.Size() > editorLayoutLimit {
		return nil, errors.New("HARMONY_EDITOR_LAYOUT_FILE_INVALID")
	}
	return os.ReadFile(path)
}

// mkdir is atomic even when a cancelled receiver races the remote EXIT trap.
// No job metadata survives a completed pair.
func editorLayoutLeave(remote string) string {
	return "set -eu\ndir=" + word(remote) + "\n" +
		"if [ -d \"$dir\" ] && ! mkdir \"$dir/finished\" 2>/dev/null; then\n" +
		"  test -d \"$dir/finished\"\n" +
		"  rm -f \"$dir/layout.json\"\n" +
		"  rmdir \"$dir/finished\" \"$dir\"\nfi\n"
}

func parseEditorJobExit(raw []byte) (int, error) {
	text := strings.TrimSpace(string(raw))
	value, err := strconv.Atoi(text)
	if err != nil || value < 0 || value > 255 || strconv.Itoa(value) != text {
		return 0, errors.New("HARMONY_EDITOR_EXIT_INVALID")
	}
	return value, nil
}
