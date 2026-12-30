package providers

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
)

type VideoPacket struct {
	Seq         string `json:"seq"`
	Codec       string `json:"codec"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	InputWidth  int    `json:"inputWidth"`
	InputHeight int    `json:"inputHeight"`
	PTS         string `json:"pts"`
	Config      bool   `json:"config"`
	Key         bool   `json:"key"`
	Session     bool   `json:"session"`
	Data        []byte `json:"data"`
	ReceivedAt  string `json:"receivedAt"`
}
type VideoReader struct {
	Reader        io.ReadCloser
	Width, Height int
	// A plain stream has no device geometry. Keep it viewable with zero
	// input dimensions until its source supplies a matching session size.
	// InlineInputSize is specific to the iOS helper; Android uses scrcpy framing.
	InlineInputSize         bool
	ResolveInputSize        func(width, height int) (int, int)
	inputWidth, inputHeight int
	seq                     uint64
}

// scrcpy5.0.1 sends codec-id once, then 12-byte session or frame headers. These flag positions are version-specific.
func NewVideoReader(r io.ReadCloser) (*VideoReader, error) {
	var header [69]byte
	if _, e := io.ReadFull(r, header[:]); e != nil {
		return nil, e
	}
	if header[0] != 0 || binary.BigEndian.Uint32(header[65:69]) != 0x68323634 {
		return nil, errors.New("unexpected pinned scrcpy video header")
	}
	return &VideoReader{Reader: r}, nil
}
func (v *VideoReader) Next() (VideoPacket, error) {
	var header [12]byte
	if _, e := io.ReadFull(v.Reader, header[:]); e != nil {
		return VideoPacket{}, e
	}
	flags := binary.BigEndian.Uint64(header[:8])
	v.seq++
	packet := VideoPacket{Seq: strconv.FormatUint(v.seq, 10), Codec: "h264", PTS: "0", Session: flags&(uint64(1)<<63) != 0}
	if packet.Session {
		width := int(binary.BigEndian.Uint32(header[4:8]))
		height := int(binary.BigEndian.Uint32(header[8:12]))
		if width < 1 || height < 1 || width > 8192 || height > 8192 {
			return packet, errors.New("scrcpy session geometry outside preview budget")
		}
		if v.InlineInputSize {
			var size [8]byte
			if _, err := io.ReadFull(v.Reader, size[:]); err != nil {
				return VideoPacket{}, err
			}
			iw, ih := int(binary.BigEndian.Uint32(size[:4])), int(binary.BigEndian.Uint32(size[4:]))
			if iw < 1 || ih < 1 || iw > 16384 || ih > 16384 {
				return VideoPacket{}, errors.New("invalid preview input geometry")
			}
			v.inputWidth, v.inputHeight = iw, ih
			v.Width, v.Height = width, height
		} else if width != v.Width || height != v.Height {
			v.Width, v.Height = width, height
			v.inputWidth, v.inputHeight = 0, 0
			if v.ResolveInputSize != nil {
				v.inputWidth, v.inputHeight = v.ResolveInputSize(width, height)
			}
		}
	}
	packet.Width, packet.Height = v.Width, v.Height
	packet.InputWidth, packet.InputHeight = v.inputWidth, v.inputHeight
	if packet.Session {
		return packet, nil
	}
	size := int(binary.BigEndian.Uint32(header[8:]))
	if size < 1 || size > 8<<20 {
		return packet, fmt.Errorf("scrcpy packet outside preview budget")
	}
	packet.Config = flags&(uint64(1)<<62) != 0
	packet.Key = flags&(uint64(1)<<61) != 0
	packet.PTS = strconv.FormatUint(flags&((uint64(1)<<61)-1), 10)
	packet.Data = make([]byte, size)
	_, e := io.ReadFull(v.Reader, packet.Data)
	return packet, e
}
func (v *VideoReader) Close() error { return v.Reader.Close() }
