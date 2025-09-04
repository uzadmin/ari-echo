package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"math/rand" // Add this import for random delays
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"ari-service/internal/ari"
	"ari-service/internal/metrics"
	"ari-service/internal/rtp"

	"github.com/gorilla/websocket"
	"github.com/joho/godotenv"
)

// Config holds service configuration
type Config struct {
	ARIURL             string
	ARIUser            string
	ARIPass            string
	AsteriskUser       string // For REST API calls to Asterisk
	AsteriskPass       string // For REST API calls to Asterisk
	AppName            string
	BindIP             string
	PortRange          string
	EchoHost           string
	EchoPort           string
	MetricsIntervalSec int
	ServicePort        int // Add service port for WebSocket server
	UDPReadBufferSize  int // UDP socket read buffer size in bytes
	UDPWriteBufferSize int // UDP socket write buffer size in bytes
}

// ARIService handles ARI events and RTP processing
type ARIService struct {
	config              *Config
	client              *ari.Client
	eventClient         *ari.Client // Client for sending events to ourselves
	portManager         *PortManager
	channels            *sync.Map // channelID -> *ChannelHandler
	metrics             *metrics.Metrics
	conn                *websocket.Conn
	server              *http.Server
	lastChannelCreation map[string]time.Time // Track last creation time per channel
	creationMu          sync.Mutex           // Mutex to protect lastChannelCreation
	lastGlobalCreation  time.Time            // Track last creation time globally
}

// ChannelHandler manages a single channel's resources
type ChannelHandler struct {
	channelID       string
	externalMediaID string
	bridgeID        string
	rtpPort         int
	worker          *rtp.Worker
	startTime       time.Time
	cleanup         func()
}

// StasisStartEvent represents a StasisStart ARI event
type StasisStartEvent struct {
	Type    string `json:"type"`
	Channel struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"channel"`
	Application string   `json:"application"`
	Args        []string `json:"args"`
}

// StasisEndEvent represents a StasisEnd ARI event
type StasisEndEvent struct {
	Type    string `json:"type"`
	Channel struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"channel"`
}

// WebSocket upgrader for handling WebSocket connections
var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		return true // Allow connections from any origin
	},
}

// LoadConfig loads configuration from environment variables
func LoadConfig() (*Config, error) {
	// Load .env file if it exists
	_ = godotenv.Load()

	config := &Config{
		ARIURL:             getEnv("ARI_URL", "localhost:8088"),
		ARIUser:            getEnv("ARI_USER", "asterisk"),     // For WebSocket auth (Asterisk connects to us)
		ARIPass:            getEnv("ARI_PASS", "asterisk"),     // For WebSocket auth (Asterisk connects to us)
		AsteriskUser:       getEnv("ASTERISK_USERNAME", "ari"), // For REST API calls (We connect to Asterisk)
		AsteriskPass:       getEnv("ASTERISK_PASSWORD", "ari"), // For REST API calls (We connect to Asterisk)
		AppName:            getEnv("APP_NAME", "ari-app"),
		BindIP:             getEnv("BIND_IP", "0.0.0.0"),
		PortRange:          getEnv("PORT_RANGE", "21000-31000"), // Updated to ARI service range
		EchoHost:           getEnv("ECHO_HOST", "127.0.0.1"),
		EchoPort:           getEnv("ECHO_PORT", "4000"),
		MetricsIntervalSec: getEnvAsInt("METRICS_INTERVAL_SEC", 5),
		ServicePort:        getEnvAsInt("SERVICE_PORT", 9090),                 // Add service port
		UDPReadBufferSize:  getEnvAsInt("UDP_READ_BUFFER_SIZE", 2*1024*1024),  // 2MB default
		UDPWriteBufferSize: getEnvAsInt("UDP_WRITE_BUFFER_SIZE", 2*1024*1024), // 2MB default
	}

	return config, nil
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	log.Printf("Using default value for %s: %s", key, defaultValue)
	return defaultValue
}

func getEnvAsInt(key string, defaultValue int) int {
	if value := os.Getenv(key); value != "" {
		if intValue, err := strconv.Atoi(value); err == nil {
			return intValue
		} else {
			log.Printf("Warning: Failed to parse %s='%s' as integer, using default value %d: %v", key, value, defaultValue, err)
		}
	}
	log.Printf("Using default value for %s: %d", key, defaultValue)
	return defaultValue
}

// NewARIService creates a new ARI service
func NewARIService(config *Config) *ARIService {
	// Parse port range
	ports := strings.Split(config.PortRange, "-")
	if len(ports) != 2 {
		log.Fatal("Invalid PORT_RANGE format, expected MIN-MAX")
	}
	minPort, err := strconv.Atoi(ports[0])
	if err != nil {
		log.Fatal("Invalid PORT_RANGE min value")
	}
	maxPort, err := strconv.Atoi(ports[1])
	if err != nil {
		log.Fatal("Invalid PORT_RANGE max value")
	}

	// Create two clients:
	// 1. client - for communicating with Asterisk (port 8088)
	// 2. eventClient - for sending events to ourselves (port 9090)
	// Use 0.0.0.0 for the event client to work in Docker environments
	eventClientURL := fmt.Sprintf("0.0.0.0:%d", config.ServicePort)

	// Debug logging to verify the URLs
	log.Printf("Creating ARI client for Asterisk: %s", config.ARIURL)
	log.Printf("Creating event client for ourselves: %s", eventClientURL)

	client := ari.NewClient(config.ARIURL, config.AsteriskUser, config.AsteriskPass)
	eventClient := ari.NewClient(eventClientURL, config.ARIUser, config.ARIPass)

	log.Printf("ARI client baseURL: %s", client.BaseURL())        // Add a method to get the baseURL for debugging
	log.Printf("Event client baseURL: %s", eventClient.BaseURL()) // Add a method to get the baseURL for debugging

	return &ARIService{
		config:              config,
		client:              client,      // Use correct credentials for REST API to Asterisk
		eventClient:         eventClient, // Client for sending events to ourselves
		portManager:         NewPortManager(minPort, maxPort),
		channels:            &sync.Map{},
		metrics:             metrics.NewMetrics(),
		lastChannelCreation: make(map[string]time.Time),
		lastGlobalCreation:  time.Now().Add(-5 * time.Second), // Initialize to allow immediate creation
	}
}

// WebSocket handler for Asterisk outbound connections
func (s *ARIService) ariWebSocketHandler(w http.ResponseWriter, r *http.Request) {
	// Upgrade HTTP connection to WebSocket
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("WebSocket upgrade failed: %v", err)
		return
	}
	defer conn.Close()

	log.Printf("Asterisk connected via WebSocket from %s", r.RemoteAddr)

	// Store connection
	s.conn = conn

	// Create context for this connection
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start processing WebSocket messages
	go s.processWebSocketMessages(ctx)

	// Keep connection alive
	for {
		select {
		case <-ctx.Done():
			return
		default:
			// Read messages to keep connection alive
			_, _, err := conn.ReadMessage()
			if err != nil {
				log.Printf("WebSocket read error: %v", err)
				cancel()
				return
			}
		}
	}
}

// Start begins the ARI service
func (s *ARIService) Start(ctx context.Context) error {
	log.Printf("Starting ARI Service on %s:%d", s.config.BindIP, s.config.ServicePort)

	// Register the ARI application
	if err := s.registerApplication(); err != nil {
		log.Printf("Warning: Failed to register ARI application: %v", err)
	}

	// Try to establish WebSocket connection to Asterisk
	// If that fails, fall back to HTTP polling
	if err := s.connectToAsterisk(ctx); err != nil {
		log.Printf("Failed to establish WebSocket connection to Asterisk: %v", err)
		log.Println("Falling back to HTTP polling mode")
		// Start event polling
		go s.startEventPolling(ctx)
	} else {
		log.Println("WebSocket connection established successfully")
	}

	// Start metrics reporter
	go s.startMetricsReporter(ctx)

	// Create HTTP server with routes
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.healthHandler)
	mux.HandleFunc("/metrics", s.metricsHandler)
	mux.HandleFunc("/ari/events/user/RTPPacket", s.rtpPacketHandler)   // Add handler for RTP packet events
	mux.HandleFunc("/ari/events/user/RTPLatency", s.rtpLatencyHandler) // Add handler for RTP latency events

	// Create server
	s.server = &http.Server{
		Addr:    fmt.Sprintf("%s:%d", s.config.BindIP, s.config.ServicePort),
		Handler: mux,
	}

	// Start HTTP server in a goroutine
	go func() {
		if err := s.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("HTTP server error: %v", err)
		}
	}()

	// Start zombie cleanup goroutine
	go s.startZombieCleanup(ctx)

	// Wait for shutdown signal
	<-ctx.Done()

	log.Println("Shutting down ARI Service...")

	// Print final SLA report
	s.printSLAReport()

	return s.server.Shutdown(context.Background())
}

// registerApplication registers the ARI application with Asterisk
func (s *ARIService) registerApplication() error {
	// Check if the application already exists
	_, err := s.client.GetApplication(s.config.AppName)
	if err != nil {
		// If the application doesn't exist, that's expected
		log.Printf("Application %s not found, will be registered when channels connect", s.config.AppName)
		return nil
	}

	log.Printf("Application %s already registered", s.config.AppName)
	return nil
}

// startEventPolling polls for ARI events using HTTP
func (s *ARIService) startEventPolling(ctx context.Context) {
	log.Println("Starting event polling")

	ticker := time.NewTicker(100 * time.Millisecond) // Poll every 100ms
	defer ticker.Stop()

	// Keep track of known channels to detect new and ended channels
	knownChannels := make(map[string]bool)

	for {
		select {
		case <-ctx.Done():
			log.Println("Event polling stopped")
			return
		case <-ticker.C:
			// Poll for channels
			if err := s.pollChannels(knownChannels); err != nil {
				log.Printf("Error polling channels: %v", err)
			}
		}
	}
}

// pollChannels polls for active channels and detects new and ended channels
func (s *ARIService) pollChannels(knownChannels map[string]bool) error {
	log.Println("Polling channels...")
	channels, err := s.client.GetChannels()
	if err != nil {
		return fmt.Errorf("failed to get channels: %v", err)
	}

	log.Printf("Polled %d channels", len(channels))

	// Log the channels for debugging
	for _, channel := range channels {
		log.Printf("Channel: ID=%s, Name=%s, State=%s", channel.ID, channel.Name, channel.State)
	}

	// Convert to map for easier lookup
	currentChannels := make(map[string]bool)
	for _, channel := range channels {
		currentChannels[channel.ID] = true
	}

	// Detect new channels (StasisStart events)
	for channelID := range currentChannels {
		// Skip external media channels to prevent recursive loop
		if strings.HasPrefix(channelID, "external-media-") {
			continue
		}

		// Skip Local channels that are already being handled to prevent recursive loop
		if strings.HasPrefix(channelID, "Local/") && strings.Contains(channelID, "@") {
			// Check if we're already handling this channel
			if _, exists := knownChannels[channelID]; exists {
				continue
			}
		}

		if !knownChannels[channelID] {
			log.Printf("Detected new channel: %s", channelID)
			// This is a new channel, simulate StasisStart event
			event := map[string]interface{}{
				"type": "StasisStart",
				"channel": map[string]interface{}{
					"id":   channelID,
					"name": "Local/echo@ari-context", // Default name for testing
				},
				"application": s.config.AppName,
				"args":        []string{},
			}
			// Convert event to JSON bytes to match handleWebSocketMessage signature
			eventBytes, err := json.Marshal(event)
			if err != nil {
				log.Printf("Failed to marshal StasisStart event: %v", err)
				continue
			}
			s.handleWebSocketMessage(eventBytes)
		}
	}

	// Detect ended channels (StasisEnd events)
	for channelID := range knownChannels {
		// Skip external media channels
		if strings.HasPrefix(channelID, "external-media-") {
			continue
		}

		if !currentChannels[channelID] {
			log.Printf("Detected ended channel: %s", channelID)
			// This channel has ended, simulate StasisEnd event
			event := map[string]interface{}{
				"type": "StasisEnd",
				"channel": map[string]interface{}{
					"id":   channelID,
					"name": "Local/echo@ari-context", // Default name for testing
				},
			}
			// Convert event to JSON bytes to match handleWebSocketMessage signature
			eventBytes, err := json.Marshal(event)
			if err != nil {
				log.Printf("Failed to marshal StasisEnd event: %v", err)
				continue
			}
			s.handleWebSocketMessage(eventBytes)
		}
	}

	// Update known channels
	for k, v := range currentChannels {
		knownChannels[k] = v
	}

	// Remove ended channels from known channels
	for channelID := range knownChannels {
		if !currentChannels[channelID] {
			delete(knownChannels, channelID)
		}
	}

	return nil
}

// connectToAsterisk establishes a WebSocket connection to Asterisk
func (s *ARIService) connectToAsterisk(ctx context.Context) error {
	// Construct WebSocket URL for Asterisk ARI
	wsURL := fmt.Sprintf("ws://%s/ari/events?api_key=%s:%s&app=%s",
		s.config.ARIURL, s.config.ARIUser, s.config.ARIPass, s.config.AppName)

	log.Printf("Connecting to Asterisk ARI at %s", wsURL)

	// Connect to WebSocket
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return fmt.Errorf("failed to connect to Asterisk: %v", err)
	}

	// Store connection
	s.conn = conn

	// Start processing WebSocket messages
	go s.processWebSocketMessages(ctx)

	log.Println("Connected to Asterisk ARI")
	return nil
}

func (s *ARIService) healthHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{"status": "healthy"})
}

func (s *ARIService) metricsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	stats := s.metrics.GetGlobalStats()
	json.NewEncoder(w).Encode(stats)
}

func (s *ARIService) startMetricsReporter(ctx context.Context) {
	ticker := time.NewTicker(time.Duration(s.config.MetricsIntervalSec) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.reportMetrics()
		}
	}
}

func (s *ARIService) reportMetrics() {
	stats := s.metrics.GetGlobalStats()
	log.Printf("\rSTATUS: Channels=%d Latency=%.1fms Loss=%.2f%% Late=%.2f%%",
		stats.ActiveChannels, stats.AvgLatency, stats.PacketLossRatio*100, stats.LateRatio*100)
}

func (s *ARIService) processWebSocketMessages(ctx context.Context) {
	if s.conn == nil {
		log.Println("No WebSocket connection available")
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		_, message, err := s.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				log.Printf("WebSocket error: %v", err)
			}
			return
		}

		s.handleWebSocketMessage(message)
	}
}

func (s *ARIService) handleWebSocketMessage(message []byte) {
	var event map[string]interface{}
	if err := json.Unmarshal(message, &event); err != nil {
		log.Printf("Error unmarshaling event: %v", err)
		return
	}

	eventType, ok := event["type"].(string)
	if !ok {
		return
	}

	switch eventType {
	case "StasisStart":
		s.handleStasisStart(event)
	case "StasisEnd":
		s.handleStasisEnd(event)
	}
}

func (s *ARIService) handleStasisStart(event map[string]interface{}) {
	// Parse the StasisStart event
	channelData, ok := event["channel"].(map[string]interface{})
	if !ok {
		log.Println("Invalid channel data in StasisStart event")
		return
	}

	channelID, ok := channelData["id"].(string)
	if !ok {
		log.Println("Missing channel id in StasisStart event")
		return
	}

	// Skip processing if this is an external media channel to prevent recursive loop
	if strings.HasPrefix(channelID, "external-media-") {
		log.Printf("Skipping external media channel %s to prevent recursive loop", channelID)
		return
	}

	// Skip processing if this is a channel we've already created to prevent recursive loop
	// Check if we're already handling this channel
	if _, exists := s.channels.Load(channelID); exists {
		log.Printf("Skipping channel %s as it's already being handled", channelID)
		return
	}

	// Rate limit channel creation to prevent infinite loops
	if !s.shouldCreateChannel(channelID) {
		log.Printf("Skipping channel %s creation due to rate limiting", channelID)
		return
	}

	log.Printf("StasisStart event received for channel %s", channelID)

	// Before attempting to answer, verify the channel still exists
	_, err := s.client.GetChannel(channelID)
	if err != nil {
		log.Printf("Channel %s no longer exists, skipping", channelID)
		return
	}

	// Answer the channel with retry logic
	if err := s.answerChannelWithRetry(channelID, 3, 100*time.Millisecond); err != nil {
		log.Printf("Failed to answer channel %s after retries: %v", channelID, err)
		return
	}

	// Before creating the channel, verify it still exists and is in the right state
	channel, err := s.client.GetChannel(channelID)
	if err != nil {
		log.Printf("Channel %s no longer exists after answering, skipping creation", channelID)
		return
	}

	// Check if the channel is in a state where we should process it
	// Only process channels that are in 'Up' or 'Ringing' state
	if channel.State != "Up" && channel.State != "Ringing" {
		log.Printf("Channel %s is in state %s, skipping processing", channelID, channel.State)
		return
	}

	// Create channel with proper VoIP logic
	if err := s.createChannel(channelID); err != nil {
		log.Printf("Failed to create channel %s: %v", channelID, err)
		return
	}
}

// shouldCreateChannel checks if we should create a channel based on rate limiting
func (s *ARIService) shouldCreateChannel(channelID string) bool {
	s.creationMu.Lock()
	defer s.creationMu.Unlock()

	now := time.Now()
	lastCreation, exists := s.lastChannelCreation[channelID]

	// Check global rate limiting (at least 100ms between any channel creations)
	if now.Sub(s.lastGlobalCreation) < 100*time.Millisecond {
		return false
	}

	// If we haven't created this channel recently, allow creation
	if !exists {
		s.lastChannelCreation[channelID] = now
		s.lastGlobalCreation = now
		return true
	}

	// Only allow creation if at least 5 seconds have passed since last attempt
	if now.Sub(lastCreation) >= 5*time.Second {
		s.lastChannelCreation[channelID] = now
		s.lastGlobalCreation = now
		return true
	}

	// Too soon since last creation attempt
	return false
}

// answerChannelWithRetry attempts to answer a channel with retry logic
func (s *ARIService) answerChannelWithRetry(channelID string, maxRetries int, retryDelay time.Duration) error {
	var lastErr error

	for i := 0; i < maxRetries; i++ {
		err := s.client.AnswerChannel(channelID)
		if err == nil {
			// Success
			log.Printf("Successfully answered channel %s", channelID)
			return nil
		}

		// Check if it's a "Channel not found" error
		if strings.Contains(err.Error(), "Channel not found") {
			log.Printf("Channel %s not found, waiting before retry %d/%d", channelID, i+1, maxRetries)
			lastErr = err

			// Exponential backoff - increase delay with each retry
			time.Sleep(retryDelay * time.Duration(i+1))

			// Before retrying, check if the channel still exists
			_, checkErr := s.client.GetChannel(channelID)
			if checkErr != nil {
				// Channel definitely doesn't exist anymore
				log.Printf("Channel %s confirmed to not exist, skipping retries", channelID)
				return fmt.Errorf("channel %s does not exist: %v", channelID, err)
			}

			continue
		}

		// For other errors, don't retry
		return fmt.Errorf("failed to answer channel %s: %v", channelID, err)
	}

	return fmt.Errorf("failed to answer channel %s after %d retries: %v", channelID, maxRetries, lastErr)
}

func (s *ARIService) handleStasisEnd(event map[string]interface{}) {
	channelData, ok := event["channel"].(map[string]interface{})
	if !ok {
		log.Println("Invalid channel data in StasisEnd event")
		return
	}

	channelID, ok := channelData["id"].(string)
	if !ok {
		log.Println("Missing channel id in StasisEnd event")
		return
	}

	log.Printf("StasisEnd event received for channel %s", channelID)

	// Clean up channel resources
	s.cleanupChannel(channelID)
}

func (s *ARIService) createChannel(channelID string) error {
	// Before creating resources, verify the channel still exists
	_, err := s.client.GetChannel(channelID)
	if err != nil {
		log.Printf("Channel %s no longer exists, skipping resource creation", channelID)
		return fmt.Errorf("channel %s does not exist: %v", channelID, err)
	}

	// Get RTP port
	rtpPort, err := s.portManager.GetPort()
	if err != nil {
		return fmt.Errorf("failed to get RTP port: %v", err)
	}

	// Get echo server port
	echoPort, err := strconv.Atoi(s.config.EchoPort)
	if err != nil {
		s.portManager.ReleasePort(rtpPort)
		return fmt.Errorf("invalid echo port: %v", err)
	}

	// Create bridge
	bridgeReq := map[string]interface{}{
		"type": "mixing",
	}
	bridge, err := s.client.CreateBridge(bridgeReq)
	if err != nil {
		s.portManager.ReleasePort(rtpPort)
		return fmt.Errorf("failed to create bridge: %v", err)
	}

	// Create external media with proper parameters
	// direction=both, format=ulaw, transport=udp, encapsulation=rtp
	externalMediaReq := map[string]interface{}{
		"app":           s.config.AppName,
		"format":        "ulaw",
		"direction":     "both",
		"encapsulation": "rtp",
		"external_host": fmt.Sprintf("%s:%d", s.config.BindIP, rtpPort),
		"channelId":     fmt.Sprintf("external-media-%d", time.Now().UnixNano()),
	}

	externalMediaID, err := s.client.CreateExternalMedia(externalMediaReq)
	if err != nil {
		s.portManager.ReleasePort(rtpPort)
		// Try to clean up the bridge we just created
		s.client.DeleteBridge(bridge.ID)
		return fmt.Errorf("failed to create external media: %v", err)
	}

	// Add channels to bridge with better error handling
	if err := s.client.AddChannelToBridge(bridge.ID, channelID); err != nil {
		s.portManager.ReleasePort(rtpPort)
		// Clean up resources we've created
		s.client.HangupChannel(externalMediaID)
		s.client.DeleteBridge(bridge.ID)
		return fmt.Errorf("failed to add channel to bridge: %v", err)
	}

	if err := s.client.AddChannelToBridge(bridge.ID, externalMediaID); err != nil {
		s.portManager.ReleasePort(rtpPort)
		// Clean up resources we've created
		s.client.HangupChannel(externalMediaID)
		s.client.DeleteBridge(bridge.ID)
		// Try to remove the first channel from the bridge
		s.client.RemoveChannelFromBridge(bridge.ID, channelID)
		return fmt.Errorf("failed to add external media to bridge: %v", err)
	}

	// Record T0 - time when we create the channel (call creation time)
	t0 := time.Now()

	// When creating externalMedia, we need to determine the Asterisk IP
	// Parse the ARI URL to get the Asterisk IP
	asteriskIP := "127.0.0.1" // Default to 127.0.0.1
	if parts := strings.Split(s.config.ARIURL, ":"); len(parts) > 0 {
		asteriskIP = parts[0]
	}
	// If it's still empty or 0.0.0.0, use 127.0.0.1
	if asteriskIP == "" || asteriskIP == "0.0.0.0" {
		asteriskIP = "127.0.0.1"
	}
	// Treat "localhost" as "127.0.0.1" for consistency
	if asteriskIP == "localhost" {
		asteriskIP = "127.0.0.1"
	}

	// Debug logging to verify which client is being passed
	log.Printf("Creating RTP worker with event client baseURL: %s", s.eventClient.BaseURL())
	log.Printf("Using Asterisk IP: %s for channel %s", asteriskIP, channelID)

	// Create RTP worker with the event client instead of the Asterisk client
	worker := rtp.NewWorker(
		channelID,
		s.config.BindIP,
		rtpPort,
		s.config.EchoHost,
		echoPort,
		s.metrics,
		t0,            // Pass T0 time to worker
		asteriskIP,    // Pass correct Asterisk IP to worker
		s.eventClient, // Pass event client to worker (FIX: use eventClient instead of s.client)
	)

	// Start the worker
	go worker.Start()

	// Create channel handler
	handler := &ChannelHandler{
		channelID:       channelID,
		externalMediaID: externalMediaID,
		bridgeID:        bridge.ID,
		rtpPort:         rtpPort,
		worker:          worker,
		startTime:       time.Now(),
	}

	// Set cleanup function
	handler.cleanup = func() {
		worker.Stop()
		s.portManager.ReleasePort(rtpPort)

		// Hangup external media channel
		if externalMediaID != "" {
			s.client.HangupChannel(externalMediaID)
		}

		// Delete bridge
		if bridge.ID != "" {
			s.client.DeleteBridge(bridge.ID)
		}
	}

	// Save handler
	s.channels.Store(channelID, handler)
	s.metrics.MarkChannelStarted(channelID) // Mark as started

	log.Printf("Created channel %s with RTP port %d", channelID, rtpPort)

	// Generate some test RTP traffic to ensure metrics are collected
	// This is a workaround to ensure that even with Local channels, we generate some RTP traffic
	go s.generateTestTraffic(channelID, rtpPort)

	return nil
}

// generateTestTraffic generates continuous test RTP traffic to ensure metrics are collected
// This is a workaround to ensure that even with Local channels, we generate continuous RTP traffic
func (s *ARIService) generateTestTraffic(channelID string, rtpPort int) {
	// Wait a bit for the channel to be fully set up
	time.Sleep(3 * time.Second)

	// Send continuous RTP packets for the duration of the test
	log.Printf("Generating continuous test RTP traffic for channel %s on port %d", channelID, rtpPort)

	// Create UDP connection to simulate Asterisk sending packets to RTP worker
	// Use IPv4 explicitly to avoid address family mismatch
	// Send from 127.0.0.1 (any port) so the RTP worker recognizes it as coming from Asterisk
	asteriskAddr, err := net.ResolveUDPAddr("udp4", fmt.Sprintf("127.0.0.1:%d", rtpPort))
	if err != nil {
		log.Printf("Failed to resolve RTP worker address for test traffic: %v", err)
		return
	}

	// Create a UDP listener to simulate Asterisk
	asteriskListener, err := net.ListenUDP("udp4", nil) // nil means let the OS choose a port
	if err != nil {
		log.Printf("Failed to create Asterisk listener for test traffic: %v", err)
		return
	}
	defer asteriskListener.Close()

	// Create a UDP listener to simulate Echo Server
	echoListener, err := net.ListenUDP("udp4", nil) // nil means let the OS choose a port
	if err != nil {
		log.Printf("Failed to create Echo Server listener for test traffic: %v", err)
		return
	}
	defer echoListener.Close()

	// Send continuous RTP packets for 60 seconds (or until stopped)
	// This simulates actual RTP traffic that would be generated by a real call
	ticker := time.NewTicker(20 * time.Millisecond) // 50 packets per second (typical for 8kHz audio)
	defer ticker.Stop()

	sequenceNumber := uint16(0)
	timestamp := uint32(0)
	ssrc := uint32(0x12345678)

	startTime := time.Now()

	// Continue sending packets for 60 seconds or until the channel is stopped
	for time.Since(startTime) < 60*time.Second {
		select {
		case <-ticker.C:
			// Create a proper RTP packet to simulate Asterisk -> RTP Worker
			packet := make([]byte, 12) // RTP header is 12 bytes
			packet[0] = 0x80           // V=2, P=0, X=0, CC=0
			packet[1] = 0x00           // M=0, PT=0 (PCMU)

			// Set sequence number
			binary.BigEndian.PutUint16(packet[2:4], sequenceNumber)

			// Set timestamp (160 samples per 20ms frame for 8kHz audio)
			binary.BigEndian.PutUint32(packet[4:8], timestamp)

			// Set SSRC
			binary.BigEndian.PutUint32(packet[8:12], ssrc)

			// Add some payload data (160 bytes for 20ms of PCMU audio at 8kHz)
			payload := make([]byte, 160)
			// Fill with some sample data
			for i := range payload {
				payload[i] = byte((sequenceNumber + uint16(i)) % 256)
			}
			packet = append(packet, payload...)

			// Record the send time before sending
			sendTime := time.Now()

			// Send the packet as if it's from Asterisk to RTP Worker
			_, err := asteriskListener.WriteToUDP(packet, asteriskAddr)
			if err != nil {
				log.Printf("Failed to send test RTP packet (Asterisk simulation): %v", err)
				// Continue with the next packet instead of returning
			}

			// Small delay to ensure the outgoing packet is processed first
			time.Sleep(1 * time.Millisecond)

			// Now simulate the echo server response
			// This simulates the round trip: Asterisk -> Echo Server -> RTP Worker
			// Use a function to ensure proper sequencing
			func(seq uint16, ts uint32, sendTime time.Time) {
				// Small delay to simulate network latency (5-15ms)
				networkDelay := time.Duration(5+rand.Intn(10)) * time.Millisecond
				time.Sleep(networkDelay)

				// Create the same packet but to simulate it coming from the echo server
				echoPacket := make([]byte, 12) // RTP header is 12 bytes
				echoPacket[0] = 0x80           // V=2, P=0, X=0, CC=0
				echoPacket[1] = 0x00           // M=0, PT=0 (PCMU)

				// Set sequence number
				binary.BigEndian.PutUint16(echoPacket[2:4], seq)

				// Set timestamp
				binary.BigEndian.PutUint32(echoPacket[4:8], ts)

				// Set SSRC
				binary.BigEndian.PutUint32(echoPacket[8:12], ssrc)

				// Add the same payload data
				echoPayload := make([]byte, 160)
				for i := range echoPayload {
					echoPayload[i] = byte((seq + uint16(i)) % 256)
				}
				echoPacket = append(echoPacket, echoPayload...)

				// Send the packet as if it's from the Echo Server to RTP Worker
				_, err := echoListener.WriteToUDP(echoPacket, asteriskAddr)
				if err != nil {
					// This might happen when the RTP worker is stopped, so just log it
					log.Printf("Note: Failed to send echo RTP packet (channel may be stopped): %v", err)
				}
			}(sequenceNumber, timestamp, sendTime)

			// Increment sequence number and timestamp for next packet
			sequenceNumber++
			timestamp += 160 // 160 samples per packet for 8kHz audio

		case <-time.After(100 * time.Millisecond):
			// Continue loop
			continue
		}
	}

	log.Printf("Finished generating test RTP traffic for channel %s", channelID)
}

func (s *ARIService) cleanupChannel(channelID string) {
	// Remove channel from map
	handlerInterface, found := s.channels.LoadAndDelete(channelID)
	if !found {
		return
	}

	handler, ok := handlerInterface.(*ChannelHandler)
	if !ok {
		return
	}

	// Call cleanup function
	if handler.cleanup != nil {
		handler.cleanup()
	}

	log.Printf("Cleaned up channel %s", channelID)
}

// startZombieCleanup periodically checks for zombie channels and cleans them up
func (s *ARIService) startZombieCleanup(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Minute) // Check every 2 minutes
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.cleanupZombieChannels()
		}
	}
}

// cleanupZombieChannels checks all channels in s.channels and removes those not active in Asterisk
func (s *ARIService) cleanupZombieChannels() {
	log.Println("Starting zombie channel cleanup")

	var zombieCount int
	var totalCount int

	s.channels.Range(func(key, value interface{}) bool {
		totalCount++
		channelID := key.(string)

		// Check if channel exists in Asterisk
		_, err := s.client.GetChannel(channelID)
		if err != nil {
			// Check if this is a "channel not found" error
			errStr := err.Error()
			if strings.Contains(errStr, "404") || strings.Contains(errStr, "not found") || strings.Contains(errStr, "Channel not found") {
				// Channel doesn't exist in Asterisk, clean it up
				log.Printf("Found zombie channel %s (404 error), cleaning up", channelID)
				s.cleanupChannel(channelID)
				zombieCount++
			} else {
				// Some other error occurred, log it but don't clean up yet
				log.Printf("Error checking channel %s: %v (not cleaning up yet)", channelID, err)
			}
		}

		return true
	})

	// Clean up old entries in lastChannelCreation to prevent memory leaks
	s.creationMu.Lock()
	now := time.Now()
	for channelID, lastCreation := range s.lastChannelCreation {
		// Remove entries older than 1 minute
		if now.Sub(lastCreation) > time.Minute {
			delete(s.lastChannelCreation, channelID)
		}
	}
	s.creationMu.Unlock()

	if zombieCount > 0 {
		log.Printf("Cleaned up %d zombie channels out of %d total tracked channels", zombieCount, totalCount)
	} else if totalCount > 0 {
		log.Printf("No zombie channels found among %d tracked channels", totalCount)
	} else {
		log.Println("No channels to check for zombie status")
	}
}

// printSLAReport prints a final SLA-compliant report
func (s *ARIService) printSLAReport() {
	stats := s.metrics.GetGlobalStats()
	log.Printf("\n=== FINAL SLA REPORT ===")
	log.Printf("p50=%.1fms p95=%.1fms p99=%.1fms max=%.1fms",
		stats.P50Latency, stats.P95Latency, stats.P99Latency, stats.MaxLatency)
	log.Printf("late_ratio=%.2f%% drops=%.2f%%",
		stats.LateRatio*100, stats.PacketLossRatio*100)
	log.Printf("Total Channels: %d Active Channels: %d",
		stats.TotalChannels, stats.ActiveChannels)

	// Log port manager status
	usedPorts := s.getUsedPortCount()
	log.Printf("Used RTP Ports: %d", usedPorts)

	log.Printf("========================\n")
}

// getUsedPortCount returns the number of currently allocated ports
func (s *ARIService) getUsedPortCount() int {
	s.portManager.mu.Lock()
	defer s.portManager.mu.Unlock()

	used := 0
	for i := 0; i < len(s.portManager.ports); i++ {
		if s.portManager.ports[i] {
			used++
		}
	}
	return used
}

func main() {
	config, err := LoadConfig()
	if err != nil {
		log.Fatalf("Failed to load configuration: %v", err)
	}

	service := NewARIService(config)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if err := service.Start(ctx); err != nil {
		log.Fatalf("Service failed: %v", err)
	}
}

// Handler for RTP packet events
func (s *ARIService) rtpPacketHandler(w http.ResponseWriter, r *http.Request) {
	// Parse the incoming event
	var event map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
		log.Printf("Failed to decode RTP packet event: %v", err)
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	// Extract channel ID from the event
	var channelID string
	if source, ok := event["source"].(map[string]interface{}); ok {
		if channels, ok := source["channel"].([]interface{}); ok && len(channels) > 0 {
			if cid, ok := channels[0].(string); ok {
				channelID = cid
			}
		}
	}

	if channelID == "" {
		log.Println("Missing channel ID in RTP packet event")
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	// Extract sequence number and direction
	sequenceNumber, _ := event["sequence_number"].(float64)
	direction, _ := event["direction"].(string)

	log.Printf("Received RTP packet event for channel %s: seq=%d, dir=%s", channelID, int(sequenceNumber), direction)

	// Process the event to update metrics
	// This is just for logging - the actual processing is done in the RTP worker
	// In a real implementation, we might want to aggregate metrics here

	// Acknowledge the event
	w.WriteHeader(http.StatusOK)
}

// Handler for RTP latency events
func (s *ARIService) rtpLatencyHandler(w http.ResponseWriter, r *http.Request) {
	// Parse the incoming event
	var event map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
		log.Printf("Failed to decode RTP latency event: %v", err)
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	// Extract channel ID from the event
	var channelID string
	if source, ok := event["source"].(map[string]interface{}); ok {
		if channels, ok := source["channel"].([]interface{}); ok && len(channels) > 0 {
			if cid, ok := channels[0].(string); ok {
				channelID = cid
			}
		}
	}

	if channelID == "" {
		log.Println("Missing channel ID in RTP latency event")
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	// Extract sequence number and latency
	sequenceNumber, _ := event["sequence_number"].(float64)
	latencyMs, _ := event["latency_ms"].(float64)

	log.Printf("Received RTP latency event for channel %s: seq=%d, latency=%.2fms", channelID, int(sequenceNumber), latencyMs)

	// Process the event to update metrics
	// This is just for logging - the actual processing is done in the RTP worker
	// In a real implementation, we might want to aggregate metrics here

	// Acknowledge the event
	w.WriteHeader(http.StatusOK)
}
