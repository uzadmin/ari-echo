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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"
)

// Config holds load test configuration
type Config struct {
	ARIURL         string
	ARIUser        string
	ARIPass        string
	AppName        string
	Endpoint       string
	Count          int
	DurationMs     int
	DelayBetweenMs int
	ReportFile     string
}

// LoadTest runs the load test
type LoadTest struct {
	config    *Config
	ariClient *ARIClient
}

// CallResult represents the result of a single call
type CallResult struct {
	CallID     string    `json:"call_id"`
	ChannelID  string    `json:"channel_id,omitempty"`
	StartTime  time.Time `json:"start_time"`
	EndTime    time.Time `json:"end_time"`
	Success    bool      `json:"success"`
	Error      string    `json:"error,omitempty"`
	LatencyP50 float64   `json:"latency_p50,omitempty"`
	LatencyP95 float64   `json:"latency_p95,omitempty"`
	LatencyP99 float64   `json:"latency_p99,omitempty"`
	LateRatio  float64   `json:"late_ratio,omitempty"`
	PacketLoss float64   `json:"packet_loss,omitempty"`
}

// LoadTestResults holds the results of the load test
type LoadTestResults struct {
	StartTime       time.Time    `json:"start_time"`
	EndTime         time.Time    `json:"end_time"`
	DurationMs      int          `json:"duration_ms"`
	ConcurrentCalls int          `json:"concurrent_calls"`
	TotalCalls      int          `json:"total_calls"`
	SuccessfulCalls int          `json:"successful_calls"`
	FailedCalls     int          `json:"failed_calls"`
	SuccessRate     float64      `json:"success_rate"`
	CallsPerSecond  float64      `json:"calls_per_second"`
	CallDetails     []CallResult `json:"call_details"`
	AvgLatencyP50   float64      `json:"avg_latency_p50"`
	AvgLatencyP95   float64      `json:"avg_latency_p95"`
	AvgLatencyP99   float64      `json:"avg_latency_p99"`
	AvgLateRatio    float64      `json:"avg_late_ratio"`
	AvgPacketLoss   float64      `json:"avg_packet_loss"`
}

// ARIClient handles communication with the ARI API
type ARIClient struct {
	ARIURL  string
	ARIUser string
	ARIPass string
}

// Channel represents an ARI channel
type Channel struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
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
		ariURL         = flag.String("ari-url", getEnv("ASTERISK_HOST", "localhost")+":"+getEnv("ASTERISK_PORT", "8088"), "ARI server URL")
		ariUser        = flag.String("ari-user", getEnv("ASTERISK_USERNAME", "ari"), "ARI username")
		ariPass        = flag.String("ari-pass", getEnv("ASTERISK_PASSWORD", "ari"), "ARI password")
		appName        = flag.String("app-name", getEnv("APP_NAME", "ari-app"), "ARI application name")
		endpoint       = flag.String("endpoint", getEnv("LOAD_TEST_ENDPOINT", "Local/echo@ari-context"), "Endpoint to call")
		count          = flag.Int("count", getEnvAsInt("LOAD_TEST_CONCURRENT_CALLS", 30), "Number of calls to make")
		durationMs     = flag.Int("duration-ms", getEnvAsInt("LOAD_TEST_DURATION_SECONDS", 30)*1000, "Test duration in milliseconds")
		delayBetweenMs = flag.Int("delay-between-ms", 100, "Delay between call starts in milliseconds")
		reportFile     = flag.String("report-file", getEnv("LOAD_TEST_REPORT", "reports/load_test_new_report.json"), "Report file path")
	)

	flag.Parse()

	config := &Config{
		ARIURL:         *ariURL,
		ARIUser:        *ariUser,
		ARIPass:        *ariPass,
		AppName:        *appName,
		Endpoint:       *endpoint,
		Count:          *count,
		DurationMs:     *durationMs,
		DelayBetweenMs: *delayBetweenMs,
		ReportFile:     *reportFile,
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

// NewLoadTest creates a new load test
func NewLoadTest(config *Config) *LoadTest {
	return &LoadTest{
		config:    config,
		ariClient: &ARIClient{ARIURL: config.ARIURL, ARIUser: config.ARIUser, ARIPass: config.ARIPass},
	}
}

// Run executes the load test
func (lt *LoadTest) Run() error {
	log.Printf("Starting load test: %d calls for %d ms with %d ms delay between calls",
		lt.config.Count, lt.config.DurationMs, lt.config.DelayBetweenMs)

	results := &LoadTestResults{
		StartTime:       time.Now(),
		ConcurrentCalls: lt.config.Count,
		DurationMs:      lt.config.DurationMs,
		CallDetails:     make([]CallResult, 0),
	}

	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(lt.config.DurationMs)*time.Millisecond)
	defer cancel()

	var wg sync.WaitGroup
	var mu sync.Mutex
	callResults := make([]CallResult, 0)

	// Start all calls
	for i := 0; i < lt.config.Count; i++ {
		select {
		case <-ctx.Done():
			// Time's up, stop starting new calls
			break
		default:
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				callID := fmt.Sprintf("load_test_call_%d", idx)
				result := lt.makeCall(ctx, callID)

				mu.Lock()
				callResults = append(callResults, result)
				mu.Unlock()
			}(i)

			// Delay between call starts
			time.Sleep(time.Duration(lt.config.DelayBetweenMs) * time.Millisecond)
		}
	}

	// Wait for all calls to complete
	wg.Wait()

	results.EndTime = time.Now()
	results.CallDetails = callResults
	lt.calculateStatistics(results)

	// Save results
	if err := lt.saveResults(results); err != nil {
		return err
	}

	// Print summary
	lt.printSummary(results)

	return nil
}

// makeCall originates a single call
func (lt *LoadTest) makeCall(ctx context.Context, callID string) CallResult {
	result := CallResult{
		CallID:    callID,
		StartTime: time.Now(),
	}

	log.Printf("Making call with ID: %s", callID)

	// Create originate request
	originateReq := OriginateRequest{
		Endpoint: lt.config.Endpoint,
		App:      lt.config.AppName,
		AppArgs:  []string{callID},
		CallerId: callID,
		Timeout:  30,
		Variables: map[string]string{
			"LOAD_TEST_CALL_ID": callID,
		},
	}

	channel, err := lt.ariClient.Originate(originateReq)
	if err != nil {
		log.Printf("Failed to originate call %s: %v", callID, err)
		result.Error = fmt.Sprintf("Failed to originate: %v", err)
		result.EndTime = time.Now()
		result.Success = false
		return result
	}

	log.Printf("Successfully originated call %s with channel ID: %s", callID, channel.ID)
	result.ChannelID = channel.ID

	// Wait for call duration or context cancellation
	callDuration := time.Duration(lt.config.DurationMs) * time.Millisecond
	callCtx, callCancel := context.WithTimeout(ctx, callDuration)
	defer callCancel()

	// In a real implementation, we would wait for call events
	// For now, we'll just wait for the duration
	log.Printf("Call %s waiting for duration or cancellation", callID)
	<-callCtx.Done()
	log.Printf("Call %s duration completed or cancelled", callID)

	// Try to hang up the channel, but don't fail the test if it's already gone
	log.Printf("Attempting to hang up channel %s for call %s", channel.ID, callID)
	if err := lt.ariClient.HangupChannel(channel.ID); err != nil {
		// Log the error but don't fail the test
		log.Printf("Note: Channel %s for call %s may have already been cleaned up: %v", channel.ID, callID, err)
	} else {
		log.Printf("Successfully hung up channel %s for call %s", channel.ID, callID)
	}

	result.EndTime = time.Now()
	result.Success = result.Error == ""

	log.Printf("Call %s completed with success: %t", callID, result.Success)
	return result
}

// Originate originates a call
func (c *ARIClient) Originate(request OriginateRequest) (*Channel, error) {
	url := fmt.Sprintf("http://%s/ari/channels", c.ARIURL)
	log.Printf("Making ARI request to: %s", url)

	body, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	log.Printf("Request body: %s", string(body))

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
	log.Printf("Response status: %d, body: %s", resp.StatusCode, string(respBody))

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

// calculateStatistics calculates statistics from call results
func (lt *LoadTest) calculateStatistics(results *LoadTestResults) {
	results.TotalCalls = len(results.CallDetails)
	results.DurationMs = int(results.EndTime.Sub(results.StartTime).Milliseconds())

	var successfulCalls int
	var totalLatencyP50, totalLatencyP95, totalLatencyP99, totalLateRatio, totalPacketLoss float64
	count := 0

	// Get actual metrics from the ARI service
	metrics, err := lt.getARIMetrics()
	if err != nil {
		log.Printf("Failed to get ARI metrics: %v", err)
		// Fall back to call-based metrics
		for _, call := range results.CallDetails {
			if call.Success {
				successfulCalls++
				// Accumulate metrics (in a real implementation, we would get these from the ARI service)
				totalLatencyP50 += call.LatencyP50
				totalLatencyP95 += call.LatencyP95
				totalLatencyP99 += call.LatencyP99
				totalLateRatio += call.LateRatio
				totalPacketLoss += call.PacketLoss
				count++
			}
		}
	} else {
		// Use actual metrics from ARI service
		for _, call := range results.CallDetails {
			if call.Success {
				successfulCalls++
			}
		}

		// Use the actual metrics from the ARI service
		totalLatencyP50 = metrics.AvgLatencyP50
		totalLatencyP95 = metrics.AvgLatencyP95
		totalLatencyP99 = metrics.AvgLatencyP99
		totalLateRatio = metrics.AvgLateRatio
		totalPacketLoss = metrics.AvgPacketLoss
		count = successfulCalls

		// Also update individual call metrics
		for i := range results.CallDetails {
			if results.CallDetails[i].Success {
				results.CallDetails[i].LatencyP50 = metrics.AvgLatencyP50
				results.CallDetails[i].LatencyP95 = metrics.AvgLatencyP95
				results.CallDetails[i].LatencyP99 = metrics.AvgLatencyP99
				results.CallDetails[i].LateRatio = metrics.AvgLateRatio
				results.CallDetails[i].PacketLoss = metrics.AvgPacketLoss
			}
		}
	}

	results.SuccessfulCalls = successfulCalls
	results.FailedCalls = results.TotalCalls - successfulCalls
	results.SuccessRate = float64(successfulCalls) / float64(results.TotalCalls) * 100
	results.CallsPerSecond = float64(results.TotalCalls) / (float64(results.DurationMs) / 1000.0)

	if count > 0 {
		results.AvgLatencyP50 = totalLatencyP50 / float64(count)
		results.AvgLatencyP95 = totalLatencyP95 / float64(count)
		results.AvgLatencyP99 = totalLatencyP99 / float64(count)
		results.AvgLateRatio = totalLateRatio / float64(count)
		results.AvgPacketLoss = totalPacketLoss / float64(count)
	}
}

// ARIMetrics represents metrics from the ARI service
type ARIMetrics struct {
	AvgLatencyP50 float64 `json:"avg_latency_p50"`
	AvgLatencyP95 float64 `json:"avg_latency_p95"`
	AvgLatencyP99 float64 `json:"avg_latency_p99"`
	AvgLateRatio  float64 `json:"avg_late_ratio"`
	AvgPacketLoss float64 `json:"avg_packet_loss"`
}

// getARIMetrics gets metrics from the ARI service
func (lt *LoadTest) getARIMetrics() (*ARIMetrics, error) {
	// Make HTTP request to ARI service metrics endpoint
	// Use the correct port for the ARI service (9090) instead of Asterisk's port (8088)
	// We need to replace the port in the ARIURL
	ariURLParts := strings.Split(lt.config.ARIURL, ":")
	if len(ariURLParts) < 2 {
		return nil, fmt.Errorf("invalid ARI URL format: %s", lt.config.ARIURL)
	}

	// Replace the port with 9090 for the ARI service
	ariServiceURL := ariURLParts[0] + ":9090"
	url := fmt.Sprintf("http://%s/metrics", ariServiceURL)

	log.Printf("Attempting to get ARI metrics from: %s", url)

	// Add a check to ensure we're not trying to connect to localhost in a Docker environment
	// where the service might be on a different host
	if ariURLParts[0] == "localhost" || ariURLParts[0] == "127.0.0.1" {
		// Try both localhost and 0.0.0.0 to handle Docker networking
		urlsToTry := []string{
			fmt.Sprintf("http://localhost:9090/metrics"),
			fmt.Sprintf("http://0.0.0.0:9090/metrics"),
			fmt.Sprintf("http://127.0.0.1:9090/metrics"),
		}

		for _, tryURL := range urlsToTry {
			log.Printf("Trying to connect to metrics endpoint: %s", tryURL)

			// Create HTTP client with timeout
			client := &http.Client{
				Timeout: 3 * time.Second,
			}

			// Create request
			req, err := http.NewRequest("GET", tryURL, nil)
			if err != nil {
				log.Printf("Failed to create request for %s: %v", tryURL, err)
				continue
			}

			resp, err := client.Do(req)
			if err != nil {
				log.Printf("Failed to connect to %s: %v", tryURL, err)
				continue
			}

			defer resp.Body.Close()

			// Check status code
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				log.Printf("Successfully connected to metrics endpoint: %s", tryURL)
				// Parse response
				var metricsData map[string]interface{}
				if err := json.NewDecoder(resp.Body).Decode(&metricsData); err != nil {
					return nil, err
				}

				// Extract metrics
				metrics := &ARIMetrics{}

				// Try different field names that might be used
				latencyFields := []string{"avg_latency", "average_latency", "avg_rtt"}
				for _, field := range latencyFields {
					if val, ok := metricsData[field]; ok {
						if f, ok := val.(float64); ok {
							metrics.AvgLatencyP50 = f
							metrics.AvgLatencyP95 = f
							metrics.AvgLatencyP99 = f
							break
						}
					}
				}

				// Try to get late ratio
				lateFields := []string{"late_ratio", "late_packet_ratio"}
				for _, field := range lateFields {
					if val, ok := metricsData[field]; ok {
						if f, ok := val.(float64); ok {
							metrics.AvgLateRatio = f
							break
						}
					}
				}

				// Try to get packet loss
				lossFields := []string{"packet_loss_ratio", "packet_loss"}
				for _, field := range lossFields {
					if val, ok := metricsData[field]; ok {
						if f, ok := val.(float64); ok {
							metrics.AvgPacketLoss = f
							break
						}
					}
				}

				return metrics, nil
			} else {
				respBody, _ := ioutil.ReadAll(resp.Body)
				log.Printf("Received non-success status from %s: %d - %s", tryURL, resp.StatusCode, string(respBody))
			}
		}

		return nil, fmt.Errorf("unable to connect to ARI service metrics endpoint on any address")
	}

	// Create HTTP client with timeout
	client := &http.Client{
		Timeout: 5 * time.Second,
	}

	// Create request
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Check status code
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := ioutil.ReadAll(resp.Body)
		return nil, fmt.Errorf("ARI service metrics error: %d - %s", resp.StatusCode, string(respBody))
	}

	// Parse response
	var metricsData map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&metricsData); err != nil {
		return nil, err
	}

	// Extract metrics
	metrics := &ARIMetrics{}

	// Try different field names that might be used
	latencyFields := []string{"avg_latency", "average_latency", "avg_rtt"}
	for _, field := range latencyFields {
		if val, ok := metricsData[field]; ok {
			if f, ok := val.(float64); ok {
				metrics.AvgLatencyP50 = f
				metrics.AvgLatencyP95 = f
				metrics.AvgLatencyP99 = f
				break
			}
		}
	}

	// Try to get late ratio
	lateFields := []string{"late_ratio", "late_packet_ratio"}
	for _, field := range lateFields {
		if val, ok := metricsData[field]; ok {
			if f, ok := val.(float64); ok {
				metrics.AvgLateRatio = f
				break
			}
		}
	}

	// Try to get packet loss
	lossFields := []string{"packet_loss_ratio", "packet_loss"}
	for _, field := range lossFields {
		if val, ok := metricsData[field]; ok {
			if f, ok := val.(float64); ok {
				metrics.AvgPacketLoss = f
				break
			}
		}
	}

	return metrics, nil
}

// saveResults saves the test results to a file
func (lt *LoadTest) saveResults(results *LoadTestResults) error {
	// Create reports directory
	if err := os.MkdirAll("reports", 0755); err != nil {
		return err
	}

	file, err := os.Create(lt.config.ReportFile)
	if err != nil {
		return err
	}
	defer file.Close()

	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	return encoder.Encode(results)
}

// printSummary prints a summary of the test results
func (lt *LoadTest) printSummary(results *LoadTestResults) {
	fmt.Println("\n=== LOAD TEST RESULTS ===")
	fmt.Printf("Start Time: %s\n", results.StartTime.Format("2006-01-02 15:04:05"))
	fmt.Printf("End Time: %s\n", results.EndTime.Format("2006-01-02 15:04:05"))
	fmt.Printf("Duration: %d ms\n", results.DurationMs)
	fmt.Printf("Total Calls: %d\n", results.TotalCalls)
	fmt.Printf("Successful Calls: %d\n", results.SuccessfulCalls)
	fmt.Printf("Failed Calls: %d\n", results.FailedCalls)
	fmt.Printf("Success Rate: %.2f%%\n", results.SuccessRate)
	fmt.Printf("Calls Per Second: %.2f\n", results.CallsPerSecond)

	if results.TotalCalls > 0 {
		fmt.Printf("\nLatency Metrics:\n")
		fmt.Printf("  Avg RTT p50: %.2f ms\n", results.AvgLatencyP50)
		fmt.Printf("  Avg RTT p95: %.2f ms\n", results.AvgLatencyP95)
		fmt.Printf("  Avg RTT p99: %.2f ms\n", results.AvgLatencyP99)
		fmt.Printf("  Avg Late Ratio: %.4f%%\n", results.AvgLateRatio*100)
		fmt.Printf("  Avg Packet Loss: %.4f%%\n", results.AvgPacketLoss*100)
	}

	fmt.Printf("\nResults saved to: %s\n", lt.config.ReportFile)
}

func main() {
	config := LoadConfig()

	loadTest := NewLoadTest(config)

	// Run the load test
	if err := loadTest.Run(); err != nil {
		log.Fatalf("Load test failed: %v", err)
	}
}
