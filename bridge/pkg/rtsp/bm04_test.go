package rtsp

import (
	"avent-webrtc-bridge/pkg/storage"
	"bytes"
	"github.com/pion/rtp"
	"net"
	"strings"
	"testing"
	"time"
)

type captureConn struct{ bytes.Buffer }

func (c *captureConn) Close() error                     { return nil }
func (c *captureConn) LocalAddr() net.Addr              { return nil }
func (c *captureConn) RemoteAddr() net.Addr             { return nil }
func (c *captureConn) SetDeadline(time.Time) error      { return nil }
func (c *captureConn) SetReadDeadline(time.Time) error  { return nil }
func (c *captureConn) SetWriteDeadline(time.Time) error { return nil }
func TestBM04RTPWaitsForPlayAndPreservesFrameTiming(t *testing.T) {
	f := NewRTPForwarder()
	f.isHEVC = true
	c := &captureConn{}
	f.AddTCPClient("test", c, 0, 2, 4)
	p := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 108, SequenceNumber: 50, Timestamp: 123456, SSRC: 10}, Payload: []byte{0x62, 1, 0x81, 0xaa}}
	f.ForwardVideoPacket(p)
	if c.Len() != 0 {
		t.Fatal("RTP sent before PLAY")
	}
	f.PlayClient("test")
	for i := 0; i < 2; i++ {
		c.Reset()
		p.SequenceNumber = uint16(50 + i)
		f.ForwardVideoPacket(p)
		b := c.Bytes()
		if len(b) < 4 || b[0] != '$' {
			t.Fatal("missing interleaved RTP")
		}
		got := &rtp.Packet{}
		if err := got.Unmarshal(b[4:]); err != nil {
			t.Fatal(err)
		}
		if got.Timestamp != 123456 || got.SequenceNumber != p.SequenceNumber || got.PayloadType != 96 {
			t.Fatal("fragment timing, sequence or payload mapping changed")
		}
		if p.PayloadType != 108 {
			t.Fatal("mutated source packet")
		}
	}
}
func TestBM04SDPAdvertisesCameraCodecs(t *testing.T) {
	s := NewRTSPServer(0, nil)
	camera := &storage.CameraInfo{Skill: `{"videos":[{"streamType":2,"codecType":4,"width":1920,"height":1080}],"audios":[{"codecType":106}]}`}
	got := s.generateSDP(camera, "rtsp://localhost/bm04")
	if !strings.Contains(got, "H265/90000") || !strings.Contains(got, "PCMA/8000") || strings.Contains(got, "H264/90000") {
		t.Fatal(got)
	}
}

func TestCopyAudioClockMatchesSamples(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scale uint32
		aac   bool
	}{
		{"BM04", 2, false}, {"legacy8k", 1, false}, {"AACAlreadyScaled", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := NewRTPForwarder()
			f.audioClockScale, f.audioAAC = tc.scale, tc.aac
			c := &captureConn{}
			f.AddTCPClient("test", c, 0, 2, 4)
			f.PlayClient("test")
			var prev uint32
			// Cross the 32-bit source timestamp boundary without changing elapsed time.
			for i := uint32(0); i < 3; i++ {
				stamp := uint32(0xffffff80) + i*128
				p := &rtp.Packet{Header: rtp.Header{Version: 2, Timestamp: stamp, SequenceNumber: uint16(i), SSRC: 42}, Payload: bytes.Repeat([]byte{0xd5}, 256)}
				c.Reset()
				f.forwardAudioPacket(p)
				var got rtp.Packet
				if err := got.Unmarshal(c.Bytes()[4:]); err != nil {
					t.Fatal(err)
				}
				wantDelta := uint32(128)
				if !tc.aac {
					wantDelta *= tc.scale
				}
				if i > 0 && got.Timestamp-prev != wantDelta {
					t.Fatal("incorrect output audio duration")
				}
				if !bytes.Equal(got.Payload, p.Payload) || p.Timestamp != stamp || got.SequenceNumber != p.SequenceNumber || got.SSRC != p.SSRC {
					t.Fatal("modified audio samples or source packet")
				}
				prev = got.Timestamp
			}
		})
	}
}

func TestRTPContinuesAcrossCameraReconnect(t *testing.T) {
	f := NewRTPForwarder()
	f.isHEVC = true
	c := &captureConn{}
	f.AddTCPClient("test", c, 0, 2, 4)
	f.PlayClient("test")
	send := func(seq uint16, ts, ssrc uint32) *rtp.Packet {
		c.Reset()
		f.ForwardVideoPacket(&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: ts, SSRC: ssrc}, Payload: []byte{1}})
		got := &rtp.Packet{}
		if err := got.Unmarshal(c.Bytes()[4:]); err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := send(40000, 900000, 7)
	f.ResetMedia()
	f.isHEVC = true
	// The replacement session restarts with lower, unrelated values.
	after := send(12, 3000, 99)
	next := send(13, 6000, 99)
	if after.SSRC != 7 || after.SequenceNumber != 40001 || int32(after.Timestamp-before.Timestamp) < 0 {
		t.Fatalf("discontinuous after reconnect: %+v", after.Header)
	}
	if next.SequenceNumber != 40002 || next.Timestamp-after.Timestamp != 3000 {
		t.Fatalf("relative timing lost: %+v", next.Header)
	}
}

func TestInjectedParameterSetsGetFreshSequenceNumbers(t *testing.T) {
	f := NewRTPForwarder()
	c := &captureConn{}
	f.AddTCPClient("test", c, 0, 2, 4)
	f.PlayClient("test")
	for i, nal := range []byte{0x67, 0x68, 0x65} { // SPS, PPS, IDR
		f.ForwardVideoPacket(&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: uint16(100 + i), Timestamp: 5000, SSRC: 1}, Payload: []byte{nal, 0}})
	}
	var seqs []uint16
	for b := c.Bytes(); len(b) >= 4; {
		n := int(b[2])<<8 | int(b[3])
		got := &rtp.Packet{}
		if err := got.Unmarshal(b[4 : 4+n]); err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, got.SequenceNumber)
		b = b[4+n:]
	}
	// SPS, PPS, injected SPS, injected PPS, IDR: strictly increasing.
	if len(seqs) != 5 {
		t.Fatalf("got %v", seqs)
	}
	for i := 1; i < len(seqs); i++ {
		if seqs[i] != seqs[i-1]+1 {
			t.Fatalf("non-monotonic sequence %v", seqs)
		}
	}
}
