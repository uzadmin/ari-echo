package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io/ioutil"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/joho/godotenv"
)

// Config holds continuous load test configuration
type Config struct {
	ARIURL              string
	ARIUser             string
	ARIPass             string
	AppName             string
	Endpoint            string
	ConcurrentCalls     int
	CallDurationSeconds int
	DelayBetweenCallsMs int
	ReportFile          string
	MetricsIntervalSec  int
}

// ContinuousLoadTest runs the continuous load test
type ContinuousLoadTest struct {
	config      *Config
	ariClient   *ARIClient
	activeCalls map[string]*ActiveCall
	mu          sync.RWMutex
	wg          sync.WaitGroup
	ctx         context.Context
	cancel      context.CancelFunc
}

// ActiveCall represents an active call
type ActiveCall struct {
	ID        string
	ChannelID string
	StartTime time.Time
	CancelFn  context.CancelFunc
}

// CallResult represents the result of a completed call
type CallResult struct {
	CallID    string    `json:"call_id"`
	ChannelID string    `json:"channel_id,omitempty"`
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`
	Success   bool      `json:"success"`
	Error     string    `json:"error,omitempty"`
	Duration  float64   `json:"duration_seconds"`
}

// ContinuousLoadTestResults holds the results of the continuous load test
type ContinuousLoadTestResults struct {
	StartTime       time.Time    `json:"start_time"`
	EndTime         time.Time    `json:"end_time"`
	DurationSeconds float64      `json:"duration_seconds"`
	ConcurrentCalls int          `json:"concurrent_calls"`
	TotalCalls      int64        `json:"total_calls"`
	SuccessfulCalls int64        `json:"successful_calls"`
	FailedCalls     int64        `json:"failed_calls"`
	SuccessRate     float64      `json:"success_rate"`
	CallsPerSecond  float64      `json:"calls_per_second"`
	CallDetails     []CallResult `json:"call_details"`
}

// ARIClient handles communication with the ARI API
type ARIClient struct {
	ARIURL  string
	ARIUser string
	ARIPass string
}

// OriginateRequest represents a request to originate a call
type OriginateRequest struct {
	Endpoint  string            `json:"endpoint"`
	App       string            `json:"app"`
	AppArgs   []string          `json:"appArgs,omitempty"`
	CallerId  string            `json:"callerId,omitempty"`
	Timeout   int               `json:"timeout,omitempty"`
	Variables map[string]string `json:"variables,omitempty"`
}

// LoadConfig loads configuration from command-line flags and environment variables
func LoadConfig() *Config {
	// Load .env file if it exists
	_ = godotenv.Load()

	var (
		ariURL              = flag.String("ari-url", getEnv("ASTERISK_HOST", "localhost")+":"+getEnv("ASTERISK_PORT", "8088"), "ARI server URL")
		ariUser             = flag.String("ari-user", getEnv("ASTERISK_USERNAME", "ari"), "ARI username")
		ariPass             = flag.String("ari-pass", getEnv("ASTERISK_PASSWORD", "ari"), "ARI password")
		appName             = flag.String("app-name", getEnv("APP_NAME", "ari-app"), "ARI application name")
		endpoint            = flag.String("endpoint", getEnv("LOAD_TEST_ENDPOINT", "Local/echo@ari-context"), "Endpoint to call")
		concurrentCalls     = flag.Int("concurrent-calls", getEnvAsInt("LOAD_TEST_CONCURRENT_CALLS", 10), "Number of concurrent calls to maintain")
		callDurationSeconds = flag.Int("call-duration-seconds", getEnvAsInt("LOAD_TEST_CALL_DURATION_SECONDS", 30), "Duration of each call in seconds")
		delayBetweenCallsMs = flag.Int("delay-between-calls-ms", 100, "Delay between starting new calls in milliseconds")
		reportFile          = flag.String("report-file", getEnv("LOAD_TEST_REPORT", "reports/continuous_load_test_report.json"), "Report file path")
		metricsIntervalSec  = flag.Int("metrics-interval-sec", getEnvAsInt("METRICS_INTERVAL_SEC", 5), "Metrics reporting interval in seconds")
	)

	flag.Parse()

	config := &Config{
		ARIURL:              *ariURL,
		ARIUser:             *ariUser,
		ARIPass:             *ariPass,
		AppName:             *appName,
		Endpoint:            *endpoint,
		ConcurrentCalls:     *concurrentCalls,
		CallDurationSeconds: *callDurationSeconds,
		DelayBetweenCallsMs: *delayBetweenCallsMs,
		ReportFile:          *reportFile,
		MetricsIntervalSec:  *metricsIntervalSec,
	}

	return config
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

// NewContinuousLoadTest creates a new continuous load test
func NewContinuousLoadTest(config *Config) *ContinuousLoadTest {
	ctx, cancel := context.WithCancel(context.Background())
	return &ContinuousLoadTest{
		config:      config,
		ariClient:   &ARIClient{ARIURL: config.ARIURL, ARIUser: config.ARIUser, ARIPass: config.ARIPass},
		activeCalls: make(map[string]*ActiveCall),
		ctx:         ctx,
		cancel:      cancel,
	}
}

// Run executes the continuous load test
func (clt *ContinuousLoadTest) Run() error {
	log.Printf("Starting continuous load test: maintaining %d concurrent calls", clt.config.ConcurrentCalls)

	// Set up signal handling for graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	// Start metrics reporting
	go clt.reportMetrics()

	// Start maintaining concurrent calls
	go clt.maintainConcurrentCalls()

	// Wait for signal to stop
	<-sigChan
	log.Println("Received shutdown signal, stopping continuous load test...")

	// Cancel all ongoing operations
	clt.cancel()

	// Wait for all calls to complete
	clt.wg.Wait()

	log.Println("Continuous load test stopped")
	return nil
}

// maintainConcurrentCalls ensures the specified number of concurrent calls are always active
func (clt *ContinuousLoadTest) maintainConcurrentCalls() {
	ticker := time.NewTicker(time.Duration(clt.config.DelayBetweenCallsMs) * time.Millisecond)
	defer ticker.Stop()

	callCounter := 0

	for {
		select {
		case <-clt.ctx.Done():
			return
		case <-ticker.C:
			// Check current active calls
			clt.mu.RLock()
			currentActive := len(clt.activeCalls)
			clt.mu.RUnlock()

			// If we need more calls, start new ones
			if currentActive < clt.config.ConcurrentCalls {
				needed := clt.config.ConcurrentCalls - currentActive
				for i := 0; i < needed; i++ {
					callCounter++
					callID := fmt.Sprintf("continuous_call_%d", callCounter)
					clt.wg.Add(1)
					go clt.makeCall(callID)
				}
			}
		}
	}
}

// makeCall originates and manages a single call
func (clt *ContinuousLoadTest) makeCall(callID string) {
	defer clt.wg.Done()

	log.Printf("Making call with ID: %s", callID)

	// Create a context for this specific call
	callCtx, callCancel := context.WithCancel(clt.ctx)

	// Register the active call
	activeCall := &ActiveCall{
		ID:        callID,
		StartTime: time.Now(),
		CancelFn:  callCancel,
	}

	clt.mu.Lock()
	clt.activeCalls[callID] = activeCall
	clt.mu.Unlock()

	// Create originate request
	originateReq := OriginateRequest{
		Endpoint: clt.config.Endpoint,
		App:      clt.config.AppName,
		AppArgs:  []string{callID},
		CallerId: callID,
		Timeout:  30,
		Variables: map[string]string{
			"LOAD_TEST_CALL_ID": callID,
		},
	}

	channel, err := clt.ariClient.Originate(originateReq)
	if err != nil {
		log.Printf("Failed to originate call %s: %v", callID, err)
		clt.completeCall(callID, "", false, fmt.Sprintf("Failed to originate: %v", err))
		return
	}

	log.Printf("Successfully originated call %s with channel ID: %s", callID, channel.ID)

	// Update the active call with channel ID
	clt.mu.Lock()
	if ac, exists := clt.activeCalls[callID]; exists {
		ac.ChannelID = channel.ID
	}
	clt.mu.Unlock()

	// Wait for call duration or context cancellation
	callDuration := time.Duration(clt.config.CallDurationSeconds) * time.Second
	durationCtx, durationCancel := context.WithTimeout(callCtx, callDuration)
	defer durationCancel()

	log.Printf("Call %s waiting for duration (%d seconds) or cancellation", callID, clt.config.CallDurationSeconds)
	<-durationCtx.Done()
	log.Printf("Call %s duration completed or cancelled", callID)

	// Try to hang up the channel
	log.Printf("Attempting to hang up channel %s for call %s", channel.ID, callID)
	if err := clt.ariClient.HangupChannel(channel.ID); err != nil {
		log.Printf("Note: Channel %s for call %s may have already been cleaned up: %v", channel.ID, callID, err)
	} else {
		log.Printf("Successfully hung up channel %s for call %s", channel.ID, callID)
	}

	// Complete the call
	clt.completeCall(callID, channel.ID, true, "")
}

// completeCall handles cleanup when a call completes
func (clt *ContinuousLoadTest) completeCall(callID, channelID string, success bool, errorMsg string) {
	endTime := time.Now()

	// Remove from active calls
	clt.mu.Lock()
	activeCall, exists := clt.activeCalls[callID]
	if exists {
		delete(clt.activeCalls, callID)
	}
	clt.mu.Unlock()

	if !exists {
		return
	}

	// Calculate duration
	duration := endTime.Sub(activeCall.StartTime).Seconds()

	log.Printf("Call %s completed with success: %t, duration: %.2f seconds", callID, success, duration)

	// In a real implementation, you might want to store results or send metrics
	// For now, we'll just log the completion
}

// reportMetrics periodically reports metrics
func (clt *ContinuousLoadTest) reportMetrics() {
	ticker := time.NewTicker(time.Duration(clt.config.MetricsIntervalSec) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-clt.ctx.Done():
			return
		case <-ticker.C:
			clt.mu.RLock()
			activeCount := len(clt.activeCalls)
			clt.mu.RUnlock()

			log.Printf("Metrics: Active calls: %d", activeCount)
		}
	}
}

// Originate originates a call
func (c *ARIClient) Originate(request OriginateRequest) (*Channel, error) {
	url := fmt.Sprintf("http://%s/ari/channels", c.ARIURL)
	log.Printf("Making ARI request to: %s", url)

	body, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}

	// Create HTTP client
	client := &http.Client{}

	// Create request
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	// Set basic auth
	req.SetBasicAuth(c.ARIUser, c.ARIPass)

	resp, err := client.Do(req)
	if err != nil {
		log.Printf("HTTP request failed: %v", err)
		return nil, err
	}
	defer resp.Body.Close()

	// Read response body
	respBody, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		log.Printf("Failed to read response body: %v", err)
		return nil, err
	}

	// Check status code
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ARI API error: %d - %s", resp.StatusCode, string(respBody))
	}

	var channel Channel
	return &channel, json.Unmarshal(respBody, &channel)
}

// HangupChannel hangs up a channel
func (c *ARIClient) HangupChannel(channelID string) error {
	url := fmt.Sprintf("http://%s/ari/channels/%s", c.ARIURL, channelID)

	// Create HTTP client
	client := &http.Client{
		Timeout: 5 * time.Second,
	}

	// Create request
	req, err := http.NewRequest("DELETE", url, nil)
	if err != nil {
		return err
	}

	// Set basic auth
	req.SetBasicAuth(c.ARIUser, c.ARIPass)

	log.Printf("Attempting to hangup channel %s", channelID)
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("Failed to send hangup request for channel %s: %v", channelID, err)
		return err
	}
	defer resp.Body.Close()

	// Check status code - 404 is acceptable as the channel may have already been cleaned up
	if resp.StatusCode == 404 {
		// Channel not found - this is OK, it may have already been cleaned up
		log.Printf("Channel %s not found (likely already cleaned up)", channelID)
		return nil
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := ioutil.ReadAll(resp.Body)
		log.Printf("ARI API error when hanging up channel %s: %d - %s", channelID, resp.StatusCode, string(respBody))
		return fmt.Errorf("ARI API error: %d - %s", resp.StatusCode, string(respBody))
	}

	log.Printf("Successfully hung up channel %s", channelID)
	return nil
}

// Channel represents an ARI channel
type Channel struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
}

func main() {
	config := LoadConfig()

	loadTest := NewContinuousLoadTest(config)

	// Run the continuous load test
	if err := loadTest.Run(); err != nil {
		log.Fatalf("Continuous load test failed: %v", err)
	}

	log.Println("Continuous load test completed")
}
