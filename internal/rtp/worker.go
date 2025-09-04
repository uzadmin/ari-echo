package rtp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"ari-service/internal/ari"
	"ari-service/internal/metrics"

	"github.com/pion/rtp"
)

// Packet represents an RTP packet with metadata
type Packet struct {
	Data           []byte
	ClientAddr     *net.UDPAddr
	IsFromAsterisk bool
	ReceiveTime    time.Time
}

// Worker handles RTP packet processing for a single channel
type Worker struct {
	channelID  string
	bindIP     string
	rtpPort    int
	echoHost   string
	echoPort   int
	metrics    *metrics.Metrics
	t0         time.Time   // Time when channel was created (call creation time)
	asteriskIP string      // IP address of Asterisk server
	ariClient  *ari.Client // ARI client for sending events

	// Store the service port for constructing event URLs
	servicePort int

	// Network connections
	conn         *net.UDPConn
	echoAddr     *net.UDPAddr
	asteriskAddr *net.UDPAddr

	// Packet processing
	packetChan      chan *Packet
	latencyTracker  *LatencyTracker
	sequenceTracker *SequenceTracker
	pacer           *PacketPacer

	// Late packet detection
	baseTimestamp uint32
	baseTime      time.Time
	mu            sync.Mutex

	// Control
	stopChan chan struct{}
	wg       sync.WaitGroup

	// Buffer sizes
	udpReadBufferSize  int
	udpWriteBufferSize int
}

// PacketPacer implements RTP packet pacing based on timestamps
type PacketPacer struct {
	baseTimestamp uint32
	baseTime      time.Time
	sampleRate    uint32
	mu            sync.Mutex
}

// NewPacketPacer creates a new packet pacer
func NewPacketPacer(sampleRate uint32) *PacketPacer {
	return &PacketPacer{
		sampleRate: sampleRate,
	}
}

// CalculateDelay calculates the delay needed before sending a packet based on its timestamp
func (p *PacketPacer) CalculateDelay(timestamp uint32) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.baseTimestamp == 0 {
		// First packet - set base time
		p.baseTimestamp = timestamp
		p.baseTime = time.Now()
		return 0
	}

	// Calculate expected time based on timestamp difference
	// For 8kHz sample rate: each timestamp unit = 1/8000 seconds = 125 microseconds
	timestampDiff := timestamp - p.baseTimestamp
	expectedTime := p.baseTime.Add(time.Duration(timestampDiff) * time.Second / time.Duration(p.sampleRate))

	// Calculate delay needed
	now := time.Now()
	if expectedTime.After(now) {
		return expectedTime.Sub(now)
	}

	return 0
}

// NewWorker creates a new RTP worker for a channel
func NewWorker(channelID, bindIP string, rtpPort int, echoHost string, echoPort int, metrics *metrics.Metrics, t0 time.Time, asteriskIP string, ariClient *ari.Client) *Worker {
	// Extract service port from the ARI client's baseURL
	servicePort := 9090 // Default to 9090
	if ariClient != nil {
		// Parse the baseURL to extract the port
		baseURL := ariClient.BaseURL()
		if parts := strings.Split(baseURL, ":"); len(parts) > 1 {
			if port, err := strconv.Atoi(parts[len(parts)-1]); err == nil {
				servicePort = port
			}
		}
	}

	log.Printf("%s [%s] INFO: Creating new RTP worker on port %d, service port: %d", time.Now().Format("2006-01-02 15:04:05"), channelID, rtpPort, servicePort)

	// Debug logging to verify servicePort value
	log.Printf("%s [%s] DEBUG: servicePort value is %d", time.Now().Format("2006-01-02 15:04:05"), channelID, servicePort)

	return &Worker{
		channelID:          channelID,
		bindIP:             bindIP,
		rtpPort:            rtpPort,
		echoHost:           echoHost,
		echoPort:           echoPort,
		metrics:            metrics,
		t0:                 t0,                       // Store the call creation time as T0
		asteriskIP:         asteriskIP,               // Store Asterisk IP
		ariClient:          ariClient,                // Use provided ARI client
		servicePort:        servicePort,              // Store service port for event URLs
		packetChan:         make(chan *Packet, 1000), // Buffered channel for packet processing
		latencyTracker:     NewLatencyTracker(),
		sequenceTracker:    NewSequenceTracker(),
		pacer:              NewPacketPacer(8000), // 8kHz sample rate
		stopChan:           make(chan struct{}),
		udpReadBufferSize:  2 * 1024 * 1024, // 2MB default
		udpWriteBufferSize: 2 * 1024 * 1024, // 2MB default
	}
}

// Start begins processing RTP packets using a concurrent model
func (w *Worker) Start() {
	// Resolve echo server address
	var err error
	w.echoAddr, err = net.ResolveUDPAddr("udp", fmt.Sprintf("%s:%d", w.echoHost, w.echoPort))
	if err != nil {
		log.Printf("Failed to resolve echo server address: %v", err)
		return
	}

	// Create UDP listener
	addr, err := net.ResolveUDPAddr("udp", fmt.Sprintf("%s:%d", w.bindIP, w.rtpPort))
	if err != nil {
		log.Printf("Failed to resolve UDP address: %v", err)
		return
	}

	w.conn, err = net.ListenUDP("udp", addr)
	if err != nil {
		log.Printf("Failed to listen on UDP port %d: %v", w.rtpPort, err)
		return
	}

	// Set buffer sizes for high throughput
	if w.udpReadBufferSize > 0 {
		w.conn.SetReadBuffer(w.udpReadBufferSize)
	}
	if w.udpWriteBufferSize > 0 {
		w.conn.SetWriteBuffer(w.udpWriteBufferSize)
	}

	log.Printf("%s [RTP Worker] INFO: Started on port %d with read buffer %d bytes, write buffer %d bytes",
		time.Now().Format("2006-01-02 15:04:05"), w.rtpPort, w.udpReadBufferSize, w.udpWriteBufferSize)

	// Start packet reader goroutine
	w.wg.Add(1)
	go w.packetReader()

	// Start packet processor goroutine
	w.wg.Add(1)
	go w.packetProcessor()
}

// packetReader reads packets from UDP connection and sends them to packetChan
func (w *Worker) packetReader() {
	defer w.wg.Done()
	defer w.conn.Close()

	buffer := make([]byte, 1500) // MTU size

	for {
		select {
		case <-w.stopChan:
			log.Printf("%s [%s] INFO: Packet reader stopped", time.Now().Format("2006-01-02 15:04:05"), w.channelID)
			return
		default:
		}

		// Set read deadline for responsive handling
		w.conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))

		n, clientAddr, err := w.conn.ReadFromUDP(buffer)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				// Continue loop
				continue
			}
			log.Printf("%s [%s] ERROR: Error reading UDP packet: %v", time.Now().Format("2006-01-02 15:04:05"), w.channelID, err)
			break
		}

		// Create packet copy to avoid data races
		packetData := make([]byte, n)
		copy(packetData, buffer[:n])

		// Determine packet source
		isFromAsterisk := w.isFromAsterisk(clientAddr)

		// Send packet to processing channel
		select {
		case w.packetChan <- &Packet{
			Data:           packetData,
			ClientAddr:     clientAddr,
			IsFromAsterisk: isFromAsterisk,
			ReceiveTime:    time.Now(),
		}:
		case <-w.stopChan:
			return
		default:
			// Channel is full, drop packet
			log.Printf("%s [%s] WARN: Packet channel full, dropping packet", time.Now().Format("2006-01-02 15:04:05"), w.channelID)
		}
	}
}

// packetProcessor processes packets from packetChan
func (w *Worker) packetProcessor() {
	defer w.wg.Done()

	for {
		select {
		case packet := <-w.packetChan:
			// Debug logging
			log.Printf("%s [%s] DEBUG: Processing packet from %s, IsFromAsterisk=%v",
				time.Now().Format("2006-01-02 15:04:05"), w.channelID, packet.ClientAddr.String(), packet.IsFromAsterisk)

			if packet.IsFromAsterisk {
				// Packet from Asterisk -> send to echo server (with pacing)
				w.handleOutgoingPacket(packet)
			} else {
				// Packet from echo server -> send back to Asterisk (calculate latency)
				w.handleIncomingPacket(packet)
			}
		case <-w.stopChan:
			log.Printf("%s [%s] INFO: Packet processor stopped", time.Now().Format("2006-01-02 15:04:05"), w.channelID)
			return
		}
	}
}

// isFromAsterisk determines if a packet is from Asterisk
func (w *Worker) isFromAsterisk(addr *net.UDPAddr) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	// Debug logging
	log.Printf("%s [%s] DEBUG: Checking if packet from %s is from Asterisk. asteriskAddr=%v, asteriskIP=%s",
		time.Now().Format("2006-01-02 15:04:05"), w.channelID, addr.String(), w.asteriskAddr, w.asteriskIP)

	// If we haven't received a packet from Asterisk yet, use the configured IP
	if w.asteriskAddr == nil {
		// Handle the case where asteriskIP is "localhost" but packet is from "127.0.0.1"
		result := false
		if w.asteriskIP == "localhost" {
			// Treat "localhost" and "127.0.0.1" as equivalent
			result = (addr.IP.String() == "127.0.0.1" || addr.IP.String() == "localhost")
		} else {
			result = addr.IP.String() == w.asteriskIP
		}
		log.Printf("%s [%s] DEBUG: asteriskAddr is nil, comparing IP %s with asteriskIP %s, result=%v",
			time.Now().Format("2006-01-02 15:04:05"), w.channelID, addr.IP.String(), w.asteriskIP, result)
		return result
	}

	// Compare with the actual address we've seen from Asterisk
	result := addr.IP.Equal(w.asteriskAddr.IP) && addr.Port == w.asteriskAddr.Port
	log.Printf("%s [%s] DEBUG: Comparing with stored asteriskAddr %s, result=%v",
		time.Now().Format("2006-01-02 15:04:05"), w.channelID, w.asteriskAddr.String(), result)
	return result
}

// handleOutgoingPacket processes packets from Asterisk to be sent to echo server with pacing
func (w *Worker) handleOutgoingPacket(packet *Packet) {
	// Parse RTP header
	rtpPacket := &rtp.Packet{}
	if err := rtpPacket.Unmarshal(packet.Data); err != nil {
		log.Printf("%s [%s] ERROR: Failed to parse RTP packet: %v", time.Now().Format("2006-01-02 15:04:05"), w.channelID, err)
		return
	}

	// Log RTP packet details for debugging (only every 100th packet to avoid log spam)
	if rtpPacket.SequenceNumber%100 == 0 {
		log.Printf("%s [%s] RTP OUT: Seq=%d, TS=%d, SSRC=%d, Payload=%d, Len=%d",
			time.Now().Format("2006-01-02 15:04:05"),
			w.channelID,
			rtpPacket.SequenceNumber,
			rtpPacket.Timestamp,
			rtpPacket.SSRC,
			rtpPacket.PayloadType,
			len(packet.Data))
	}

	// Store the Asterisk address for sending packets back later
	w.mu.Lock()
	if w.asteriskAddr == nil {
		// Make a copy of the address to avoid race conditions
		addr := &net.UDPAddr{
			IP:   make([]byte, len(packet.ClientAddr.IP)),
			Port: packet.ClientAddr.Port,
			Zone: packet.ClientAddr.Zone,
		}
		copy(addr.IP, packet.ClientAddr.IP)
		w.asteriskAddr = addr
		log.Printf("%s [%s] INFO: Set Asterisk address to %s", time.Now().Format("2006-01-02 15:04:05"), w.channelID, addr.String())
	}
	w.mu.Unlock()

	// Send sequence number and timestamp event to Stasis app with error handling
	// Use the service port directly instead of relying on the client's baseURL
	eventData := map[string]interface{}{
		"sequence_number": rtpPacket.SequenceNumber,
		"timestamp":       rtpPacket.Timestamp,
		"ssrc":            rtpPacket.SSRC,
		"direction":       "outgoing",
		"send_time":       time.Now().UnixNano(),
	}

	// Debug logging to verify servicePort value
	log.Printf("%s [%s] DEBUG: Using servicePort %d for outgoing packet event", time.Now().Format("2006-01-02 15:04:05"), w.channelID, w.servicePort)

	// Create a custom URL using the service port - use 0.0.0.0 instead of 127.0.0.1 to match the server binding
	// In Docker environments, we need to use 0.0.0.0 to reach the service bound to all interfaces
	url := fmt.Sprintf("http://0.0.0.0:%d/ari/events/user/RTPPacket", w.servicePort)

	// Send event directly instead of using the client's SendEvent method
	if err := w.sendEventDirectly(url, "RTPPacket", w.channelID, eventData); err != nil {
		// Log the error but don't let it stop packet processing
		log.Printf("%s [%s] WARN: Failed to send RTP packet event: %v", time.Now().Format("2006-01-02 15:04:05"), w.channelID, err)
		// Continue processing even if event sending fails
	}

	// Initialize baseTimestamp and baseTime for late packet detection on first packet
	w.mu.Lock()
	if w.baseTimestamp == 0 {
		w.baseTimestamp = rtpPacket.Timestamp
		w.baseTime = time.Now()
	}
	w.mu.Unlock()

	// Record send time for latency tracking
	w.latencyTracker.RecordSent(rtpPacket.SequenceNumber, time.Now())

	// Track sequence numbers for drop detection
	w.sequenceTracker.TrackOutgoing(rtpPacket.SequenceNumber)

	// Record outgoing packet for metrics
	w.metrics.RecordOutgoingPacket(w.channelID)

	// Calculate delay based on RTP timestamp (pacing)
	delay := w.pacer.CalculateDelay(rtpPacket.Timestamp)

	// Apply pacing delay if needed
	if delay > 0 {
		time.Sleep(delay)
	}

	// Forward packet to echo server
	_, err := w.conn.WriteToUDP(packet.Data, w.echoAddr)
	if err != nil {
		log.Printf("%s [%s] ERROR: Failed to send packet to echo server: %v", time.Now().Format("2006-01-02 15:04:05"), w.channelID, err)
	}
}

// handleIncomingPacket processes packets from echo server to be sent back to Asterisk
func (w *Worker) handleIncomingPacket(packet *Packet) {
	// Parse RTP header
	rtpPacket := &rtp.Packet{}
	if err := rtpPacket.Unmarshal(packet.Data); err != nil {
		log.Printf("%s [%s] ERROR: Failed to parse RTP packet: %v", time.Now().Format("2006-01-02 15:04:05"), w.channelID, err)
		return
	}

	// Log RTP packet details for debugging (only every 100th packet to avoid log spam)
	if rtpPacket.SequenceNumber%100 == 0 {
		log.Printf("%s [%s] RTP IN: Seq=%d, TS=%d, SSRC=%d, Payload=%d, Len=%d",
			time.Now().Format("2006-01-02 15:04:05"),
			w.channelID,
			rtpPacket.SequenceNumber,
			rtpPacket.Timestamp,
			rtpPacket.SSRC,
			rtpPacket.PayloadType,
			len(packet.Data))
	}

	// Send sequence number and timestamp event to Stasis app with error handling
	// Use the service port directly instead of relying on the client's baseURL
	eventData := map[string]interface{}{
		"sequence_number": rtpPacket.SequenceNumber,
		"timestamp":       rtpPacket.Timestamp,
		"ssrc":            rtpPacket.SSRC,
		"direction":       "incoming",
		"receive_time":    time.Now().UnixNano(),
	}

	// Debug logging to verify servicePort value
	log.Printf("%s [%s] DEBUG: Using servicePort %d for incoming packet event", time.Now().Format("2006-01-02 15:04:05"), w.channelID, w.servicePort)

	// Create a custom URL using the service port - use 0.0.0.0 instead of 127.0.0.1 to match the server binding
	// In Docker environments, we need to use 0.0.0.0 to reach the service bound to all interfaces
	url := fmt.Sprintf("http://0.0.0.0:%d/ari/events/user/RTPPacket", w.servicePort)

	// Send event directly instead of using the client's SendEvent method
	if err := w.sendEventDirectly(url, "RTPPacket", w.channelID, eventData); err != nil {
		// Log the error but don't let it stop packet processing
		log.Printf("%s [%s] WARN: Failed to send RTP packet event: %v", time.Now().Format("2006-01-02 15:04:05"), w.channelID, err)
		// Continue processing even if event sending fails
	}

	// Calculate latency using sequence number correlation
	if latency, found := w.latencyTracker.GetLatency(rtpPacket.SequenceNumber); found {
		// Record the latency in metrics
		w.metrics.RecordLatency(w.channelID, float64(latency.Milliseconds()))

		// Track sequence numbers for drop detection
		dropped := w.sequenceTracker.TrackIncoming(rtpPacket.SequenceNumber)
		if dropped > 0 {
			w.metrics.RecordDroppedPackets(w.channelID, int64(dropped))
		}

		// Check for late packets based on RTP timestamp
		if isLate := w.checkLatePacket(rtpPacket, time.Now()); isLate {
			w.metrics.RecordLatePacket(w.channelID)
		}

		// Send latency event to Stasis app with error handling
		// Create a custom URL using the service port - use 0.0.0.0 instead of 127.0.0.1 to match the server binding
		// In Docker environments, we need to use 0.0.0.0 to reach the service bound to all interfaces
		latencyURL := fmt.Sprintf("http://0.0.0.0:%d/ari/events/user/RTPLatency", w.servicePort)

		// Debug logging to verify servicePort value for latency event
		log.Printf("%s [%s] DEBUG: Using servicePort %d for latency event", time.Now().Format("2006-01-02 15:04:05"), w.channelID, w.servicePort)

		latencyEventData := map[string]interface{}{
			"sequence_number": rtpPacket.SequenceNumber,
			"latency_ms":      latency.Milliseconds(),
			"timestamp":       rtpPacket.Timestamp,
			"ssrc":            rtpPacket.SSRC,
		}

		if err := w.sendEventDirectly(latencyURL, "RTPLatency", w.channelID, latencyEventData); err != nil {
			// Log the error but don't let it stop packet processing
			log.Printf("%s [%s] WARN: Failed to send RTP latency event: %v", time.Now().Format("2006-01-02 15:04:05"), w.channelID, err)
			// Continue processing even if event sending fails
		}
	} else {
		// Packet not found in tracker - this could be a duplicate, late, or lost packet
		// Instead of just warning, let's track it as a potential issue
		log.Printf("%s [%s] WARN: Packet with sequence number %d not found in tracker", time.Now().Format("2006-01-02 15:04:05"), w.channelID, rtpPacket.SequenceNumber)

		// Still track incoming sequence numbers for drop detection even if we can't calculate latency
		dropped := w.sequenceTracker.TrackIncoming(rtpPacket.SequenceNumber)
		if dropped > 0 {
			w.metrics.RecordDroppedPackets(w.channelID, int64(dropped))
		}
	}

	// Send packet back to Asterisk
	w.mu.Lock()
	asteriskAddr := w.asteriskAddr
	w.mu.Unlock()

	if asteriskAddr != nil {
		_, err := w.conn.WriteToUDP(packet.Data, asteriskAddr)
		if err != nil {
			log.Printf("%s [%s] ERROR: Failed to send packet to Asterisk: %v", time.Now().Format("2006-01-02 15:04:05"), w.channelID, err)
		}
	}
}

// checkLatePacket determines if a packet is late based on RTP timestamp
// Implements the exact formula: t_expected(ts)=t0+(ts−ts0)/8000; late если t_actual>t_expected+3мс
func (w *Worker) checkLatePacket(packet *rtp.Packet, receiveTime time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.baseTimestamp == 0 {
		w.baseTimestamp = packet.Timestamp
		w.baseTime = time.Now()
		return false
	}

	// Calculate expected time using the exact formula:
	// t_expected(ts) = t0 + (ts - ts0) / 8000
	// where ts0 is baseTimestamp and t0 is baseTime
	timestampDiff := int64(packet.Timestamp - w.baseTimestamp)
	expectedTime := w.baseTime.Add(time.Duration(timestampDiff) * time.Second / 8000)

	// Late if actual time is more than expected time + 3ms
	// Using 3ms as the exact threshold as specified in requirements
	deadline := expectedTime.Add(3 * time.Millisecond)
	return receiveTime.After(deadline)
}

// Stop stops the RTP worker gracefully
func (w *Worker) Stop() {
	log.Printf("%s [%s] INFO: Stopping RTP worker", time.Now().Format("2006-01-02 15:04:05"), w.channelID)
	close(w.stopChan)
	w.wg.Wait() // Wait for all goroutines to finish
	log.Printf("%s [%s] INFO: RTP worker stopped", time.Now().Format("2006-01-02 15:04:05"), w.channelID)
}

// sendEventDirectly sends a custom event directly to the specified URL
func (w *Worker) sendEventDirectly(url, eventType, channelID string, data map[string]interface{}) error {
	// Prepare the request body
	request := map[string]interface{}{
		"application": "ari-app",
		"source": map[string]interface{}{
			"channel": []string{channelID},
		},
	}

	// Add custom data
	for k, v := range data {
		request[k] = v
	}

	body, err := json.Marshal(request)
	if err != nil {
		return err
	}

	// Create HTTP client with timeout
	client := &http.Client{
		Timeout: 5 * time.Second,
	}

	// Create request
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	// Set basic auth from the ARI client
	// We need to extract the username and password from the client
	// Since we don't have direct access, we'll use default credentials
	// In a production environment, these should be passed to the worker
	// Set basic auth from the ARI client
	req.SetBasicAuth(w.ariClient.Username(), w.ariClient.Password())

	// Add retry logic with exponential backoff to prevent infinite loops
	maxRetries := 3
	for i := 0; i < maxRetries; i++ {
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			// Success
			return nil
		}

		// If this is a connection error, log it but don't retry immediately
		if strings.Contains(err.Error(), "connection refused") || strings.Contains(err.Error(), "dial tcp") {
			log.Printf("WARN: Connection refused when sending event %s for channel %s, attempt %d/%d", eventType, channelID, i+1, maxRetries)
			// Wait before retry with exponential backoff
			time.Sleep(time.Duration(i+1) * 100 * time.Millisecond)
			continue
		}

		// For other errors, don't retry
		break
	}

	return err
}

// setSocketOptions is deprecated - using SetReadBuffer/SetWriteBuffer instead
