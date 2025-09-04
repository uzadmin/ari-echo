#!/bin/bash

# Enhanced ARI Service Runner with Multiple Test Modes
# This script provides different test scenarios for the ARI service
#
# Usage:
#   ./run.sh              # Regular test with default parameters
#   ./run.sh prod         # Production-like test with higher load
#   ./run.sh 100call      # 100 concurrent calls test

set -e

PROJECT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$PROJECT_ROOT"

echo "=== Enhanced ARI Service Runner ==="
echo "Project root: $PROJECT_ROOT"

# Function to check if running inside Docker
is_running_in_docker() {
    [ -f /.dockerenv ] || grep -q docker /proc/self/cgroup 2>/dev/null
}

# Function to check if a service is responding
check_service() {
    local url=$1
    local service_name=$2
    local timeout=30
    local count=0
    
    echo "Checking $service_name..."
    while ! curl -s "$url" > /dev/null; do
        count=$((count + 1))
        if [ $count -gt $timeout ]; then
            echo "Error: $service_name did not respond within $timeout seconds"
            return 1
        fi
        echo "Waiting for $service_name... ($count/$timeout)"
        sleep 1
    done
    
    echo "$service_name is responding"
    return 0
}

# Function to get environment variable with fallback
get_env() {
    local var_name=$1
    local default_value=$2
    local env_value="${!var_name}"
    
    if [ -n "$env_value" ]; then
        echo "$env_value"
    else
        echo "$default_value"
    fi
}

# Load environment variables from .env file with fallbacks
echo ""
echo "Loading environment variables..."
echo "==============================="

# Load .env file if it exists
if [ -f ".env" ]; then
    echo "Loading .env file"
    source .env
else
    echo "No .env file found"
fi

# Export environment variables with fallbacks
export ASTERISK_HOST=$(get_env "ASTERISK_HOST" "localhost")
export ASTERISK_PORT=$(get_env "ASTERISK_PORT" "8088")
export ASTERISK_USERNAME=$(get_env "ASTERISK_USERNAME" "ari")
export ASTERISK_PASSWORD=$(get_env "ASTERISK_PASSWORD" "ari")
export ASTERISK_APP_NAME=$(get_env "ASTERISK_APP_NAME" "ari-service")

export ARI_URL=$(get_env "ARI_URL" "localhost:8088")
export ARI_USER=$(get_env "ARI_USER" "asterisk")
export ARI_PASS=$(get_env "ARI_PASS" "asterisk")
export APP_NAME=$(get_env "APP_NAME" "ari-app")

export BIND_IP=$(get_env "BIND_IP" "0.0.0.0")
export PORT_RANGE=$(get_env "PORT_RANGE" "21000-31000")

export ECHO_HOST=$(get_env "ECHO_HOST" "localhost")
export ECHO_PORT=$(get_env "ECHO_PORT" "4000")

export METRICS_INTERVAL_SEC=$(get_env "METRICS_INTERVAL_SEC" "5")

export LOAD_TEST_CONCURRENT_CALLS=$(get_env "LOAD_TEST_CONCURRENT_CALLS" "10")
export LOAD_TEST_DURATION_SECONDS=$(get_env "LOAD_TEST_DURATION_SECONDS" "60")
export LOAD_TEST_CALL_DURATION_SECONDS=$(get_env "LOAD_TEST_CALL_DURATION_SECONDS" "30")
export LOAD_TEST_ENDPOINT=$(get_env "LOAD_TEST_ENDPOINT" "Local/echo@ari-context")
export LOAD_TEST_REPORT=$(get_env "LOAD_TEST_REPORT" "reports/load_test_report.json")

export SERVICE_BIND_IP=$(get_env "SERVICE_BIND_IP" "0.0.0.0")
export SERVICE_PORT=$(get_env "SERVICE_PORT" "9090")

echo "Environment variables loaded:"
echo "  ASTERISK_HOST: $ASTERISK_HOST"
echo "  ASTERISK_PORT: $ASTERISK_PORT"
echo "  ARI_URL: $ARI_URL"
echo "  APP_NAME: $APP_NAME"
echo "  BIND_IP: $BIND_IP"
echo "  PORT_RANGE: $PORT_RANGE"
echo "  ECHO_HOST: $ECHO_HOST"
echo "  ECHO_PORT: $ECHO_PORT"
echo "  Running in Docker: $(is_running_in_docker && echo "Yes" || echo "No")"

# Create necessary directories
mkdir -p bin logs reports tmp

# Function to start services if needed
start_services_if_needed() {
    # Check if running in Docker
    if is_running_in_docker; then
        echo "Running in Docker - services should already be started by entrypoint"
        echo "Checking if services are running..."
        if curl -s http://localhost:9090/health > /dev/null; then
            echo "ARI service is already running and healthy"
        else
            echo "Warning: ARI service may not be running properly"
        fi
        return
    fi

    # Check if ARI service is already running
    if ! pgrep -f "ari-service" > /dev/null 2>&1; then
        echo "Starting ARI service in background..."
        ./bin/ari-service > logs/ari-service.log 2>&1 &
        ARI_PID=$!
        echo "ARI service started with PID: $ARI_PID"
        
        # Wait a bit for initialization
        sleep 3
        
        # Check if ARI service is running
        if ! kill -0 $ARI_PID 2>/dev/null; then
            echo "Error: ARI service failed to start"
            exit 1
        fi
    else
        ARI_PID=$(pgrep -f "ari-service")
        echo "ARI service is already running with PID: $ARI_PID"
    fi

    # Check if echo server is already running
    if ! pgrep -f "echo-server" > /dev/null 2>&1; then
        echo "Starting Echo server in background..."
        ./bin/echo-server > logs/echo-server.log 2>&1 &
        ECHO_PID=$!
        echo "Echo server started with PID: $ECHO_PID"
        
        # Wait a bit for initialization
        sleep 2
        
        # Check if Echo server is running
        if ! kill -0 $ECHO_PID 2>/dev/null; then
            echo "Error: Echo server failed to start"
            # Only kill ARI service if we started it
            if [ -n "$ARI_PID" ]; then
                kill $ARI_PID 2>/dev/null || true
            fi
            exit 1
        fi
    else
        ECHO_PID=$(pgrep -f "echo-server")
        echo "Echo server is already running with PID: $ECHO_PID"
    fi
}

# Function to run production test
run_production_test() {
    echo ""
    echo "=== RUNNING PRODUCTION TEST ==="
    echo "50 calls over 5 minutes (300 seconds)"
    echo "================================"
    
    # Set production test parameters (using values from .env with fallbacks)
    export LOAD_TEST_CONCURRENT_CALLS=${PROD_TEST_CONCURRENT_CALLS:-50}
    export LOAD_TEST_DURATION_SECONDS=${PROD_TEST_DURATION_SECONDS:-300}
    export LOAD_TEST_CALL_DURATION_SECONDS=${PROD_TEST_CALL_DURATION_SECONDS:-60}
    export LOAD_TEST_REPORT=reports/prod_test_report.json
    
    # Run the test
    run_load_test
}

# Function to run 100 calls over 10 minutes test
run_hundred_call_test() {
    echo ""
    echo "=== RUNNING 100 CALLS OVER 10 MINUTES TEST ==="
    echo "100 calls over 10 minutes (600 seconds) with 30-minute call duration"
    echo "=================================================================="
    
    # Set test parameters (using values from .env with fallbacks)
    export LOAD_TEST_CONCURRENT_CALLS=${HUNDRED_CALL_TEST_CONCURRENT_CALLS:-100}
    export LOAD_TEST_DURATION_SECONDS=${HUNDRED_CALL_TEST_DURATION_SECONDS:-600}
    export LOAD_TEST_CALL_DURATION_SECONDS=${HUNDRED_CALL_TEST_CALL_DURATION_SECONDS:-1800}
    export LOAD_TEST_REPORT=reports/hundred_call_test_report.json
    
    # Run the test
    run_load_test
}

# Function to run load test
run_load_test() {
    echo "Starting load test..."
    echo "Concurrent calls: $LOAD_TEST_CONCURRENT_CALLS"
    echo "Test duration: $LOAD_TEST_DURATION_SECONDS seconds"
    echo "Call duration: $LOAD_TEST_CALL_DURATION_SECONDS seconds"

    # Check if services are running before starting the test
    if ! check_service "http://localhost:9090/health" "ARI Service"; then
        echo "Error: ARI Service is not available"
        # Try to start services if they're not running
        echo "Attempting to start required services..."
        start_services_if_needed
        sleep 5
        
        # Check again
        if ! check_service "http://localhost:9090/health" "ARI Service"; then
            echo "Error: ARI Service is still not available"
            exit 1
        fi
    fi

    # Function to display real-time metrics
    display_metrics() {
        echo ""
        echo "Real-time Metrics:"
        echo "=================="
        while true; do
            if curl -s http://localhost:9090/metrics > /tmp/metrics.json 2>/dev/null; then
                echo -n "Channels: $(jq -r '.active_channels' /tmp/metrics.json) | "
                echo -n "RTT p50: $(jq -r '.p50_latency' /tmp/metrics.json)ms | "
                echo -n "RTT p95: $(jq -r '.p95_latency' /tmp/metrics.json)ms | "
                echo -n "RTT p99: $(jq -r '.p99_latency' /tmp/metrics.json)ms | "
                echo -n "Max RTT: $(jq -r '.max_latency' /tmp/metrics.json)ms"
                echo ""
                echo -n "Packet Loss: $(jq -r '.packet_loss_ratio' /tmp/metrics.json) | "
                echo -n "Late Packets: $(jq -r '.late_ratio' /tmp/metrics.json)"
                echo -e "\n"
            fi
            sleep 5
        done
    }

    # Run load test in background and display metrics
    echo "Running load test in background..."
    # Use load-test-new instead of load-test
    timeout $((LOAD_TEST_DURATION_SECONDS + 120)) ./bin/load-test-new \
        --count=$LOAD_TEST_CONCURRENT_CALLS \
        --duration-ms=$((LOAD_TEST_DURATION_SECONDS * 1000)) \
        --delay-between-ms=100 > logs/load-test.log 2>&1 &
    LOAD_TEST_PID=$!

    # Display metrics while load test is running (only if jq is available)
    if command -v jq >/dev/null 2>&1; then
        display_metrics &
        METRICS_PID=$!
    fi

    # Wait for load test to complete
    if wait $LOAD_TEST_PID 2>/dev/null; then
        echo "Load test completed successfully"
        LOAD_TEST_SUCCESS=true
    else
        echo "Load test failed"
        LOAD_TEST_SUCCESS=false
    fi

    # Kill the metrics display process if it was started
    if command -v jq >/dev/null 2>&1 && [ -n "$METRICS_PID" ]; then
        kill $METRICS_PID 2>/dev/null || true
    fi
}

# Step 2: Build Components
echo ""
echo "Step 2: Building Components"
echo "=========================="

go build -buildvcs=false -o bin/ari-service ./cmd/ari-service
go build -buildvcs=false -o bin/echo-server ./cmd/echo
go build -buildvcs=false -o bin/load-test ./cmd/load_test
go build -buildvcs=false -o bin/load-test-new ./cmd/load_test_new

echo "All components built successfully"

# Step 3: Start ARI Service
echo ""
echo "Step 3: Starting ARI Service"
echo "==========================="

# Start services if needed
start_services_if_needed

# Wait for the service to be ready
if ! check_service "http://localhost:9090/health" "ARI Service"; then
    echo "Error: ARI Service is not responding"
    exit 1
fi

echo "ARI service is running"

# Step 4: Start Echo Server
echo ""
echo "Step 4: Starting Echo Server"
echo "==========================="

echo "Echo server is running"

# Step 5: Run Load Test
echo ""
echo "Step 5: Running Load Test"
echo "========================"

# Check if production test is requested
if [ "$1" = "prod" ]; then
    run_production_test
elif [ "$1" = "100call" ]; then
    run_hundred_call_test
else
    run_load_test
fi

# Step 6: Generate Report
echo ""
echo "Step 6: Generating Report"
echo "========================"

# Stop services only if we started them and not in Docker environment
if ! is_running_in_docker; then
    echo "Stopping services..."
    # Only kill processes if we started them (check if PID is from our script)
    if [ -n "$ECHO_PID" ] && kill -0 $ECHO_PID 2>/dev/null; then
        kill $ECHO_PID 2>/dev/null || true
    fi
    if [ -n "$ARI_PID" ] && kill -0 $ARI_PID 2>/dev/null; then
        kill $ARI_PID 2>/dev/null || true
    fi

    # Wait for services to stop
    sleep 2
fi

# Generate summary report
REPORT_FILE="reports/summary_report.txt"
echo "Generating summary report: $REPORT_FILE"

# Get final metrics
if curl -s http://localhost:9090/metrics > /tmp/final_metrics.json 2>/dev/null; then
    FINAL_METRICS_AVAILABLE=true
else
    FINAL_METRICS_AVAILABLE=false
fi

cat > "$REPORT_FILE" << EOF
ARI Service Load Test Summary Report
===================================
Generated: $(date)
Project: ARI Service with RTP Latency Measurement
Location: $PROJECT_ROOT

Test Configuration:
- Test Type: $(if [ "$1" = "prod" ]; then echo "PRODUCTION TEST"; else echo "REGULAR TEST"; fi)
- Concurrent Calls: $LOAD_TEST_CONCURRENT_CALLS
- Test Duration: $LOAD_TEST_DURATION_SECONDS seconds
- Call Duration: $LOAD_TEST_CALL_DURATION_SECONDS seconds
- Echo Server: $ECHO_HOST:$ECHO_PORT
- ARI Service: $BIND_IP:$PORT_RANGE

Test Result: $(if [ "$LOAD_TEST_SUCCESS" = true ]; then echo "SUCCESS"; else echo "FAILED"; fi)

Files Generated:
- ARI Service Log: logs/ari-service.log
- Echo Server Log: logs/echo-server.log
- Load Test Results: $LOAD_TEST_REPORT

Final Metrics:
$(if [ "$FINAL_METRICS_AVAILABLE" = true ]; then
    if command -v jq >/dev/null 2>&1; then
        cat << METRICS
- Total Channels: $(jq -r '.total_channels' /tmp/final_metrics.json)
- Active Channels: $(jq -r '.active_channels' /tmp/final_metrics.json)
- Total Latencies: $(jq -r '.total_latencies' /tmp/final_metrics.json)
- RTT p50: $(jq -r '.p50_latency' /tmp/final_metrics.json) ms
- RTT p95: $(jq -r '.p95_latency' /tmp/final_metrics.json) ms
- RTT p99: $(jq -r '.p99_latency' /tmp/final_metrics.json) ms
- Max RTT: $(jq -r '.max_latency' /tmp/final_metrics.json) ms
- Average RTT: $(jq -r '.avg_latency' /tmp/final_metrics.json) ms
- Packet Loss Ratio: $(jq -r '.packet_loss_ratio' /tmp/final_metrics.json)
- Late Packet Ratio: $(jq -r '.late_ratio' /tmp/final_metrics.json)
METRICS
    else
        echo "Metrics available but jq not installed for parsing"
    fi
else
    echo "No metrics available"
fi)

To view detailed results:
- Load test: cat $LOAD_TEST_REPORT
- Service logs: cat logs/ari-service.log

To restart services:
- ARI Service: ./bin/ari-service
- Echo Server: ./bin/echo-server
- Load Test: ./bin/load-test-new

Health Check:
- ARI Service: curl http://localhost:9090/health
- Metrics: curl http://localhost:9090/metrics
EOF

echo ""
echo "=== EXECUTION COMPLETE ==="
echo "Summary report: $REPORT_FILE"
echo ""

if [ "$LOAD_TEST_SUCCESS" = true ]; then
    echo "✅ All steps completed successfully!"
    echo ""
    echo "Quick Results:"
    if [ -f "$LOAD_TEST_REPORT" ] && command -v jq >/dev/null 2>&1; then
        success_rate=$(jq -r '.success_rate' $LOAD_TEST_REPORT)
        if [ "$success_rate" != "null" ]; then
            echo "Success Rate: $success_rate%"
        fi
        
        avg_latency=$(jq -r '.avg_latency_p50' $LOAD_TEST_REPORT)
        if [ "$avg_latency" != "null" ] && [ "$avg_latency" != "0" ]; then
            echo "Average Latency: $avg_latency ms"
        fi
    fi
    echo ""
    echo "Final RTT Metrics:"
    if [ "$FINAL_METRICS_AVAILABLE" = true ] && command -v jq >/dev/null 2>&1; then
        p50=$(jq -r '.p50_latency' /tmp/final_metrics.json)
        p95=$(jq -r '.p95_latency' /tmp/final_metrics.json)
        p99=$(jq -r '.p99_latency' /tmp/final_metrics.json)
        max_rtt=$(jq -r '.max_latency' /tmp/final_metrics.json)
        packet_loss=$(jq -r '.packet_loss_ratio' /tmp/final_metrics.json)
        late_packets=$(jq -r '.late_ratio' /tmp/final_metrics.json)
        
        echo "RTT p50: $p50 ms"
        echo "RTT p95: $p95 ms"
        echo "RTT p99: $p99 ms"
        echo "Max RTT: $max_rtt ms"
        echo "Packet Loss: $packet_loss"
        echo "Late Packets: $late_packets"
    fi
else
    echo "❌ Load test failed. Check logs for details."
    exit 1
fi

echo ""
echo "To view full results:"
echo "cat $REPORT_FILE"
echo "cat $LOAD_TEST_REPORT"