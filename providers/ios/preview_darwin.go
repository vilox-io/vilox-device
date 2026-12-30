//go:build darwin

package ios

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/vilox-io/vilox-device/contracts"
	"github.com/vilox-io/vilox-device/processgroup"
	"github.com/vilox-io/vilox-device/providers"
)

// SupportsVideo reports whether live H.264 hardware capture via the isolated
// vilox-ios-preview helper is available for this USB physical iOS device.
func (p *Provider) SupportsVideo(d contracts.Device) bool {
	if p.PreviewHelper == "" || d.Platform != "ios" || d.Kind != "physical" {
		return false
	}
	_, simulator, err := iosTarget(d)
	if err != nil || simulator {
		return false
	}
	hasUSB := false
	for _, carrier := range d.Presence.Carriers {
		if carrier.Kind == "usb" {
			hasUSB = true
			break
		}
	}
	if !hasUSB {
		return false
	}
	checkCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(checkCtx, p.PreviewHelper, "--check-auth")
	return cmd.Run() == nil
}

func (p *Provider) physicalDeviceName(ctx context.Context, udid string) string {
	raw, err := p.physicalInfo(ctx, udid, "details")
	if err != nil {
		return ""
	}
	var response struct {
		Result struct {
			Properties struct {
				State struct {
					Name string `json:"name"`
				} `json:"state"`
			} `json:"properties"`
			DeviceProperties struct {
				Name string `json:"name"`
			} `json:"deviceProperties"`
		} `json:"result"`
	}
	if contracts.DecodeJSON(raw, &response) != nil {
		return ""
	}
	if response.Result.Properties.State.Name != "" {
		return response.Result.Properties.State.Name
	}
	return response.Result.DeviceProperties.Name
}

type iosPreviewProcess struct {
	stdout *os.File
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once

	mu      sync.Mutex
	sizes   map[[2]int][2]int
	errCode string
}

func (c *iosPreviewProcess) Read(p []byte) (int, error) {
	n, err := c.stdout.Read(p)
	if err != nil {
		if err == io.EOF {
			<-c.done
			if code := c.failure(); code != "" {
				return n, errors.New(code)
			}
		}
	}
	return n, err
}

func (c *iosPreviewProcess) inputSize(width, height int) (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if pair, ok := c.sizes[[2]int{width, height}]; ok {
		return pair[0], pair[1]
	}
	return 0, 0
}

func (c *iosPreviewProcess) failure() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.errCode
}

func (c *iosPreviewProcess) readStderr(r io.Reader) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "IOS_PREVIEW_SIZE ") {
			fields := strings.Fields(line)
			if len(fields) == 5 {
				ew, e1 := strconv.Atoi(fields[1])
				eh, e2 := strconv.Atoi(fields[2])
				iw, e3 := strconv.Atoi(fields[3])
				ih, e4 := strconv.Atoi(fields[4])
				if e1 == nil && e2 == nil && e3 == nil && e4 == nil && ew > 0 && eh > 0 && iw > 0 && ih > 0 {
					c.mu.Lock()
					c.sizes[[2]int{ew, eh}] = [2]int{iw, ih}
					c.mu.Unlock()
				}
			}
		} else if strings.HasPrefix(line, "IOS_PREVIEW_") {
			c.mu.Lock()
			if c.errCode == "" {
				c.errCode = line
			}
			c.mu.Unlock()
		}
	}
}

func (c *iosPreviewProcess) Close() error {
	var err error
	c.once.Do(func() {
		err = c.stdout.Close()
		c.cancel()
		<-c.done
	})
	return err
}

// Video launches the disposable vilox-ios-preview helper process to stream
// 60fps VideoToolbox H.264 for a USB physical iPhone without loading
// CoreMediaIO into the Engine process.
func (p *Provider) Video(ctx context.Context, d contracts.Device, _ string) (*providers.VideoReader, error) {
	if p.PreviewHelper == "" {
		return nil, errors.New("DEVICE_PREVIEW_UNSUPPORTED")
	}
	if !p.SupportsVideo(d) {
		return nil, errors.New("DEVICE_PREVIEW_UNSUPPORTED")
	}
	udid, simulator, err := iosTarget(d)
	if err != nil || simulator {
		return nil, errors.New("DEVICE_PREVIEW_UNSUPPORTED")
	}
	deviceName := p.physicalDeviceName(ctx, udid)

	life, cancel := context.WithCancel(context.Background())
	args := []string{"--udid", udid}
	if deviceName != "" {
		args = append(args, "--name", deviceName)
	}
	cmd := exec.CommandContext(life, p.PreviewHelper, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return processgroup.Signal(cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 500 * time.Millisecond

	outR, outW, err := os.Pipe()
	if err != nil {
		cancel()
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		cancel()
		return nil, err
	}
	cmd.Stdout = outW
	cmd.Stderr = errW

	if err := cmd.Start(); err != nil {
		_ = outR.Close()
		_ = outW.Close()
		_ = errR.Close()
		_ = errW.Close()
		cancel()
		return nil, errors.Join(errors.New("IOS_PREVIEW_START_FAILED"), err)
	}
	_ = outW.Close()
	_ = errW.Close()

	owned := &iosPreviewProcess{
		stdout: outR,
		cancel: cancel,
		done:   make(chan struct{}),
		sizes:  map[[2]int][2]int{},
	}
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		defer errR.Close()
		owned.readStderr(errR)
	}()
	go func() {
		_ = cmd.Wait()
		<-stderrDone
		close(owned.done)
	}()
	go func() {
		select {
		case <-ctx.Done():
			_ = owned.Close()
		case <-owned.done:
		}
	}()

	reader, err := providers.NewVideoReader(owned)
	if err != nil {
		_ = owned.Close()
		if code := owned.failure(); code != "" {
			return nil, errors.New(code)
		}
		return nil, err
	}
	reader.ResolveInputSize = owned.inputSize
	return reader, nil
}
