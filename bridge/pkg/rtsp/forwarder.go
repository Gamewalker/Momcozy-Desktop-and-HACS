package rtsp

import (
	"avent-webrtc-bridge/pkg/core"
	"avent-webrtc-bridge/pkg/utils"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"
)

// RTP transport mode (UDP or TCP)
type TransportMode int

const (
	TransportUDP TransportMode = iota
	TransportTCP               // Interleaved
)

type RTPForwarder struct {
	clients map[string]*RTPClient
	mutex   sync.RWMutex

	// RTP session info
	audioPayloadType uint8
	audioEncoder     *AudioEncoder
	audioAAC         bool
	audioClockScale  uint32
	isHEVC           bool
	videoSSRC        uint32
	audioSSRC        uint32

	// Packet count
	firstVideoPacket bool
	firstAudioPacket bool

	// H264 SPS/PPS cache for parameter set injection
	spsPacket *rtp.Packet
	ppsPacket *rtp.Packet

	// Output RTP continuity across camera-side reconnects
	video, audio rtpRebase

	OnBackchannelAudio func(*rtp.Packet)
}

type RTPClient struct {
	playing       bool
	sessionID     string
	transportMode TransportMode

	// UDP transport - Outgoing connections (server -> client)
	videoConn *net.UDPConn // For sending video to client
	audioConn *net.UDPConn // For sending audio to client

	// UDP transport - Client addresses
	videoAddr *net.UDPAddr
	audioAddr *net.UDPAddr

	// UDP transport - Client ports
	videoRTPPort          int // Client's video receiving port
	audioRTPPort          int // Client's audio receiving port
	backchannelClientPort int // Client's backchannel sending port

	// UDP backchannel listeners (server side)
	backchannelListener     *net.UDPConn // Server's RTP listener for backchannel
	backchannelRTCPListener *net.UDPConn // Server's RTCP listener for backchannel
	backchannelServerPort   int          // Server's RTP listening port
	backchannelRTCPPort     int          // Server's RTCP listening port

	// TCP interleaved transport
	tcpConn             net.Conn
	videoRTPChannel     byte
	audioRTPChannel     byte
	backAudioRTPChannel byte

	lastActivity time.Time
}

func NewRTPForwarder() *RTPForwarder {
	return &RTPForwarder{
		clients:          make(map[string]*RTPClient),
		videoSSRC:        0, // Default SSRC for video
		audioSSRC:        1, // Default SSRC for audio
		firstVideoPacket: true,
		firstAudioPacket: true,
	}
}

// ResetMedia prepares a forwarder for a replacement WebRTC session while
// retaining RTSP transports and their playing state. Viewers can therefore
// continue receiving packets on the same RTSP connection after a camera-side
// disconnect.
func (rf *RTPForwarder) ResetMedia() {
	rf.stopAudioEncoder()
	rf.mutex.Lock()
	defer rf.mutex.Unlock()
	rf.audioPayloadType = 0
	rf.audioAAC = false
	rf.audioClockScale = 0
	rf.isHEVC = false
	rf.videoSSRC = 0
	rf.audioSSRC = 1
	rf.firstVideoPacket = true
	rf.firstAudioPacket = true
	rf.spsPacket = nil
	rf.ppsPacket = nil
	rf.video.reset = true
	rf.audio.reset = true
}

// rtpRebase keeps one SSRC and continuous sequence numbers and timestamps for
// RTSP viewers. A replacement WebRTC session starts with new random values;
// VLC (live555) drops packets whose sequence number is "older" than the last
// one and maps a timestamp jump to a far-off presentation time, so without
// this the picture freezes and VLC aborts after 10 s without usable data.
type rtpRebase struct {
	started, reset  bool
	ssrc, tsOff     uint32
	seqOff, lastSeq uint16
	lastTs          uint32
	lastAt          time.Time
}

func (r *rtpRebase) apply(p *rtp.Packet, rate uint32) {
	if !r.started {
		r.started, r.ssrc = true, p.SSRC
	} else if r.reset {
		r.seqOff = r.lastSeq + 1 - p.SequenceNumber
		r.tsOff = r.lastTs + uint32(time.Since(r.lastAt).Seconds()*float64(rate)) - p.Timestamp
	}
	r.reset = false
	p.SSRC = r.ssrc
	p.SequenceNumber += r.seqOff
	p.Timestamp += r.tsOff
	r.lastSeq, r.lastTs, r.lastAt = p.SequenceNumber, p.Timestamp, time.Now()
}

func (rf *RTPForwarder) SetBackchannelHandler(handler func(*rtp.Packet)) {
	rf.mutex.Lock()
	rf.OnBackchannelAudio = handler
	rf.mutex.Unlock()
}

func (rf *RTPForwarder) ForwardBackchannel(packet *rtp.Packet) {
	rf.mutex.RLock()
	handler := rf.OnBackchannelAudio
	rf.mutex.RUnlock()
	if handler != nil {
		handler(packet)
	}
}

func (rf *RTPForwarder) AddUDPClient(sessionID string, videoRTPPort, audioRTPPort int) error {
	rf.mutex.Lock()
	defer rf.mutex.Unlock()

	// Check if client already exists
	if client, exists := rf.clients[sessionID]; exists {
		// Update existing client with new ports
		client.videoRTPPort = videoRTPPort
		client.audioRTPPort = audioRTPPort
		client.lastActivity = time.Now()

		// Create new connections if needed
		if videoRTPPort > 0 && client.videoConn == nil {
			videoAddr, _ := net.ResolveUDPAddr("udp", fmt.Sprintf("localhost:%d", videoRTPPort))
			videoConn, _ := net.DialUDP("udp", nil, videoAddr)
			client.videoAddr = videoAddr
			client.videoConn = videoConn
		}

		if audioRTPPort > 0 && client.audioConn == nil {
			audioAddr, _ := net.ResolveUDPAddr("udp", fmt.Sprintf("localhost:%d", audioRTPPort))
			audioConn, _ := net.DialUDP("udp", nil, audioAddr)
			client.audioAddr = audioAddr
			client.audioConn = audioConn
		}

		return nil
	}

	client := &RTPClient{
		sessionID:     sessionID,
		transportMode: TransportUDP,
		videoRTPPort:  videoRTPPort,
		audioRTPPort:  audioRTPPort,
		lastActivity:  time.Now(),
	}

	// Create video connection if port provided
	if videoRTPPort > 0 {
		videoAddr, err := net.ResolveUDPAddr("udp", fmt.Sprintf("localhost:%d", videoRTPPort))
		if err != nil {
			return fmt.Errorf("failed to resolve video UDP address: %v", err)
		}

		videoConn, err := net.DialUDP("udp", nil, videoAddr)
		if err != nil {
			return fmt.Errorf("failed to create video UDP connection: %v", err)
		}

		client.videoAddr = videoAddr
		client.videoConn = videoConn
	}

	// Create audio connection if port provided
	if audioRTPPort > 0 {
		audioAddr, err := net.ResolveUDPAddr("udp", fmt.Sprintf("localhost:%d", audioRTPPort))
		if err != nil {
			if client.videoConn != nil {
				client.videoConn.Close()
			}
			return fmt.Errorf("failed to resolve audio UDP address: %v", err)
		}

		audioConn, err := net.DialUDP("udp", nil, audioAddr)
		if err != nil {
			if client.videoConn != nil {
				client.videoConn.Close()
			}
			return fmt.Errorf("failed to create audio UDP connection: %v", err)
		}

		client.audioAddr = audioAddr
		client.audioConn = audioConn
	}

	rf.clients[sessionID] = client

	core.Logger.Trace().Msgf("Added UDP RTP client %s (video port:%d, audio port:%d)",
		sessionID, videoRTPPort, audioRTPPort)
	return nil
}

func (rf *RTPForwarder) SetupUDPBackchannel(sessionID string, clientPort int) (int, error) {
	rf.mutex.Lock()
	defer rf.mutex.Unlock()

	client, exists := rf.clients[sessionID]
	if !exists {
		return 0, fmt.Errorf("client %s not found", sessionID)
	}

	if client.transportMode != TransportUDP {
		return 0, fmt.Errorf("client %s is not using UDP transport", sessionID)
	}

	// Store client's backchannel port
	client.backchannelClientPort = clientPort

	// If listeners already exist, return existing port
	if client.backchannelListener != nil {
		return client.backchannelServerPort, nil
	}

	// Allocate consecutive ports for RTP/RTCP
	portPair, err := utils.DefaultPortAllocator.GetConsecutiveUDPPorts(nil, 10)
	if err != nil {
		return 0, fmt.Errorf("failed to allocate UDP ports for backchannel: %v", err)
	}

	// Store listeners and ports
	client.backchannelListener = portPair.RTPListener
	client.backchannelRTCPListener = portPair.RTCPListener
	client.backchannelServerPort = portPair.RTPPort
	client.backchannelRTCPPort = portPair.RTCPPort

	// Start goroutines to handle incoming packets
	go rf.handleUDPBackchannelRTP(sessionID, client.backchannelListener)
	go rf.handleUDPBackchannelRTCP(client.backchannelRTCPListener)

	core.Logger.Trace().Msgf("Setup UDP backchannel for client %s (client ports:%d-%d, server ports:%d-%d)",
		sessionID, clientPort, clientPort+1, portPair.RTPPort, portPair.RTCPPort)

	return portPair.RTPPort, nil
}

func (rf *RTPForwarder) AddTCPClient(sessionID string, conn net.Conn, videoRTPChannel, audioRTPChannel, backAudioRTPChannel byte) error {
	rf.mutex.Lock()
	defer rf.mutex.Unlock()

	// Check if client already exists, update it
	if existingClient, exists := rf.clients[sessionID]; exists {
		core.Logger.Trace().Msgf("TCP client %s already exists, updating channels (video:%d->%d, audio:%d->%d, back:%d->%d)",
			sessionID, existingClient.videoRTPChannel, videoRTPChannel, existingClient.audioRTPChannel, audioRTPChannel, existingClient.backAudioRTPChannel, backAudioRTPChannel)
		existingClient.videoRTPChannel = videoRTPChannel
		existingClient.audioRTPChannel = audioRTPChannel
		existingClient.backAudioRTPChannel = backAudioRTPChannel
		existingClient.lastActivity = time.Now()
		return nil
	}

	client := &RTPClient{
		sessionID:           sessionID,
		transportMode:       TransportTCP,
		tcpConn:             conn,
		videoRTPChannel:     videoRTPChannel,
		audioRTPChannel:     audioRTPChannel,
		backAudioRTPChannel: backAudioRTPChannel,
		lastActivity:        time.Now(),
	}

	rf.clients[sessionID] = client

	core.Logger.Trace().Msgf("Added TCP RTP client %s (video channel:%d, audio channel:%d, back audio channel:%d)",
		sessionID, videoRTPChannel, audioRTPChannel, backAudioRTPChannel)
	return nil
}

func (rf *RTPForwarder) RemoveClient(sessionID string) {
	rf.mutex.Lock()
	defer rf.mutex.Unlock()

	if client, exists := rf.clients[sessionID]; exists {
		if client.transportMode == TransportUDP {
			if client.videoConn != nil {
				client.videoConn.Close()
			}
			if client.audioConn != nil {
				client.audioConn.Close()
			}
			if client.backchannelListener != nil {
				client.backchannelListener.Close()
			}
			if client.backchannelRTCPListener != nil {
				client.backchannelRTCPListener.Close()
			}
		}

		delete(rf.clients, sessionID)
		core.Logger.Trace().Msgf("Removed RTP client %s", sessionID)
	}
}

func isDeadClientError(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "connection reset by peer") ||
		strings.Contains(msg, "use of closed network connection")
}

func (rf *RTPForwarder) getNALType(packet *rtp.Packet) byte {
	if len(packet.Payload) == 0 {
		return 0
	}
	nalType := packet.Payload[0] & 0x1F
	if nalType == 28 && len(packet.Payload) > 1 {
		// FU-A: real NAL type is in second byte, only on start bit
		if packet.Payload[1]&0x80 != 0 {
			return packet.Payload[1] & 0x1F
		}
		return 0
	}
	return nalType
}

func (rf *RTPForwarder) cacheSTAP(packet *rtp.Packet) {
	// STAP-A (type 24): contains multiple NAL units including SPS/PPS
	payload := packet.Payload[1:] // skip STAP-A header byte
	for len(payload) > 2 {
		nalSize := int(payload[0])<<8 | int(payload[1])
		payload = payload[2:]
		if nalSize > len(payload) {
			break
		}
		nalType := payload[0] & 0x1F
		if nalType == 7 || nalType == 8 {
			rf.cacheNAL(packet, nalType)
		}
		payload = payload[nalSize:]
	}
}

func (rf *RTPForwarder) cacheNAL(packet *rtp.Packet, nalType byte) {
	switch nalType {
	case 7:
		rf.spsPacket = packet.Clone()
	case 8:
		rf.ppsPacket = packet.Clone()
	}
}

func (rf *RTPForwarder) ForwardVideoPacket(packet *rtp.Packet) {
	rf.mutex.Lock()

	if len(rf.clients) == 0 {
		rf.mutex.Unlock()
		return
	}

	// Preserve camera frame timestamps across fragmented RTP packets.
	packet = packet.Clone()
	packet.PayloadType = 96

	if rf.isHEVC {
		rf.video.apply(packet, 90000)
		rf.forwardVideoData(packet)
		rf.mutex.Unlock()
		return
	}
	nalType := rf.getNALType(packet)

	// Cache SPS (7), PPS (8), and STAP-A (24) which may contain both
	switch nalType {
	case 7:
		rf.spsPacket = packet.Clone()
	case 8:
		rf.ppsPacket = packet.Clone()
	case 24:
		rf.cacheSTAP(packet)
	}

	// Before an IDR keyframe (5), inject cached SPS/PPS. They take the IDR's
	// timestamp and the next sequence numbers; their original, older numbers
	// would be discarded by the viewer.
	if nalType == 5 && rf.spsPacket != nil && rf.ppsPacket != nil {
		for _, ps := range []*rtp.Packet{rf.spsPacket.Clone(), rf.ppsPacket.Clone()} {
			ps.SequenceNumber, ps.Timestamp, ps.Marker = packet.SequenceNumber, packet.Timestamp, false
			rf.video.apply(ps, 90000)
			rf.video.seqOff++
			rf.forwardVideoData(ps)
		}
	}

	rf.video.apply(packet, 90000)
	rf.forwardVideoData(packet)
	rf.mutex.Unlock()
}

func (rf *RTPForwarder) forwardVideoData(packet *rtp.Packet) {
	data, err := packet.Marshal()
	if err != nil {
		core.Logger.Error().Err(err).Msg("Error marshaling video RTP packet")
		return
	}

	var deadClients []string

	for sessionID, client := range rf.clients {
		if !client.playing {
			continue
		}
		client.lastActivity = time.Now()

		if client.transportMode == TransportUDP {
			if client.videoConn != nil {
				if _, err := client.videoConn.Write(data); err != nil {
					if isDeadClientError(err) {
						deadClients = append(deadClients, sessionID)
					} else {
						core.Logger.Error().Err(err).Msgf("Error forwarding video packet to UDP client %s", sessionID)
					}
				} else if rf.firstVideoPacket {
					rf.firstVideoPacket = false
					core.Logger.Trace().Msgf("Successfully sent first video packet to UDP client %s on port %d",
						sessionID, client.videoRTPPort)
				}
			}
		} else if client.transportMode == TransportTCP {
			if client.tcpConn != nil {
				if err := rf.sendInterleavedRTP(client.tcpConn, client.videoRTPChannel, data); err != nil {
					if isDeadClientError(err) {
						deadClients = append(deadClients, sessionID)
					} else {
						core.Logger.Error().Err(err).Msgf("Error forwarding video packet to TCP client %s", sessionID)
					}
				} else if rf.firstVideoPacket {
					rf.firstVideoPacket = false
					core.Logger.Info().Msgf("Successfully sent first video packet to TCP client %s on channel %d",
						sessionID, client.videoRTPChannel)
				}
			}
		}
	}

	if len(deadClients) > 0 {
		for _, id := range deadClients {
			core.Logger.Info().Msgf("Removing dead video client %s", id)
			if c := rf.clients[id]; c != nil && c.tcpConn != nil {
				c.tcpConn.Close()
			}
			delete(rf.clients, id)
		}
	}
}

func (rf *RTPForwarder) ForwardAudioPacket(packet *rtp.Packet) {
	rf.mutex.RLock()
	encoder, aac := rf.audioEncoder, rf.audioAAC
	rf.mutex.RUnlock()
	if aac {
		if encoder != nil {
			encoder.Write(packet)
		}
		return
	}
	rf.forwardAudioPacket(packet)
}

func (rf *RTPForwarder) stopAudioEncoder() {
	rf.mutex.Lock()
	encoder := rf.audioEncoder
	rf.audioEncoder = nil
	rf.mutex.Unlock()
	if encoder != nil {
		encoder.Close()
	}
}

func (rf *RTPForwarder) forwardAudioPacket(packet *rtp.Packet) {
	rf.mutex.Lock()
	defer rf.mutex.Unlock()

	if len(rf.clients) == 0 {
		return
	}

	packet = packet.Clone()
	packet.PayloadType = rf.audioPayloadType
	// AAC already uses its output clock; scale only original BM04 G.711.
	if !rf.audioAAC && rf.audioClockScale > 1 {
		packet.Timestamp *= rf.audioClockScale
	}
	rate := uint32(16000) // AAC output clock advertised in the SDP
	if !rf.audioAAC {
		rate = 8000 * max(rf.audioClockScale, 1)
	}
	rf.audio.apply(packet, rate)

	// Serialize packet
	data, err := packet.Marshal()
	if err != nil {
		core.Logger.Error().Err(err).Msg("Error marshaling audio RTP packet")
		return
	}

	// Forward to all clients
	for sessionID, client := range rf.clients {
		if !client.playing {
			continue
		}
		client.lastActivity = time.Now()

		if client.transportMode == TransportUDP {
			if client.audioConn != nil {
				if _, err := client.audioConn.Write(data); err != nil {
					core.Logger.Error().Err(err).Msgf("Error forwarding audio packet to UDP client %s", sessionID)
				} else if rf.firstAudioPacket {
					rf.firstAudioPacket = false
					core.Logger.Trace().Msgf("Successfully sent first audio packet to UDP client %s on port %d",
						sessionID, client.audioRTPPort)
				}
			}
		} else if client.transportMode == TransportTCP {
			if client.tcpConn != nil {
				if err := rf.sendInterleavedRTP(client.tcpConn, client.audioRTPChannel, data); err != nil {
					if isDeadClientError(err) {
						client.tcpConn.Close()
						delete(rf.clients, sessionID)
					}
					core.Logger.Error().Err(err).Msgf("Error forwarding audio packet to TCP client %s", sessionID)
				} else if rf.firstAudioPacket {
					rf.firstAudioPacket = false
					core.Logger.Trace().Msgf("Successfully sent first audio packet to TCP client %s on channel %d",
						sessionID, client.audioRTPChannel)
				}
			}
		}
	}
}

func (rf *RTPForwarder) Stop() {
	rf.stopAudioEncoder()
	// Reset SSRCs
	rf.videoSSRC = 0
	rf.audioSSRC = 1

	// Reset first packet flags
	rf.firstVideoPacket = true
	rf.firstAudioPacket = true

	// Clear all clients
	for sessionID := range rf.clients {
		rf.RemoveClient(sessionID)
	}

	core.Logger.Trace().Msg("RTPForwarder stopped and all clients cleared")
}

func (rf *RTPForwarder) GetClientCount() int {
	rf.mutex.Lock()
	defer rf.mutex.Unlock()
	return len(rf.clients)
}

func (rf *RTPForwarder) CleanupInactiveClients(timeout time.Duration) {
	rf.mutex.Lock()
	defer rf.mutex.Unlock()

	now := time.Now()
	var toRemove []string

	for sessionID, client := range rf.clients {
		if now.Sub(client.lastActivity) > timeout {
			toRemove = append(toRemove, sessionID)
		}
	}

	for _, sessionID := range toRemove {
		if client, exists := rf.clients[sessionID]; exists {
			if client.transportMode == TransportUDP {
				if client.videoConn != nil {
					client.videoConn.Close()
				}
				if client.audioConn != nil {
					client.audioConn.Close()
				}
				if client.backchannelListener != nil {
					client.backchannelListener.Close()
				}
				if client.backchannelRTCPListener != nil {
					client.backchannelRTCPListener.Close()
				}
			}
			delete(rf.clients, sessionID)
			core.Logger.Trace().Msgf("Cleaned up inactive RTP client %s", sessionID)
		}
	}
}

func (rf *RTPForwarder) handleUDPBackchannelRTP(sessionID string, listener *net.UDPConn) {
	defer listener.Close()

	buffer := make([]byte, 1500)

	for {
		n, _, err := listener.ReadFromUDP(buffer)
		if err != nil {
			if !strings.Contains(err.Error(), "closed") {
				core.Logger.Error().Err(err).Msgf("Error reading UDP RTP backchannel for client %s", sessionID)
			}
			break
		}

		// Parse RTP packet
		packet := &rtp.Packet{}
		if err := packet.Unmarshal(buffer[:n]); err != nil {
			continue
		}

		// Forward to WebRTC bridge
		rf.ForwardBackchannel(packet)
	}
}

func (rf *RTPForwarder) handleUDPBackchannelRTCP(listener *net.UDPConn) {
	defer listener.Close()

	buffer := make([]byte, 1500)

	for {
		_, _, err := listener.ReadFromUDP(buffer)
		if err != nil {
			// Ignore
			break
		}

		// Simply discard RTCP packets
	}
}

func (rf *RTPForwarder) sendInterleavedRTP(conn net.Conn, channel byte, rtpData []byte) error {
	// Interleaved format: $ + channel + length(2 bytes) + RTP data
	header := make([]byte, 4)
	header[0] = '$'                     // Magic byte
	header[1] = channel                 // Channel number
	header[2] = byte(len(rtpData) >> 8) // Length high byte
	header[3] = byte(len(rtpData))      // Length low byte

	// Send header + data in one write to avoid fragmentation
	fullPacket := append(header, rtpData...)
	// A stalled viewer must not indefinitely block encoder shutdown or other
	// media clients. The forwarder mutex serializes these media writes.
	if err := conn.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	defer conn.SetWriteDeadline(time.Time{})

	if _, err := conn.Write(fullPacket); err != nil {
		return err
	}

	return nil
}

func (rf *RTPForwarder) PlayClient(id string) {
	rf.mutex.Lock()
	defer rf.mutex.Unlock()
	if c := rf.clients[id]; c != nil {
		c.playing = true
	}
}
