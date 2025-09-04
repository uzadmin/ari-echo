#!/bin/bash

# Continuous Load Test Runner
# This script starts the continuous load test that maintains a constant number of calls

set -e

PROJECT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$PROJECT_ROOT"

echo "=== Continuous Load Test Runner ==="
echo "Project root: $PROJECT_ROOT"

# Function to check if running inside Docker
is_running_in_docker() {
    [ -f /.dockerenv ] || grep -q docker /proc/self/cgroup 2>/dev/null
}

# Parse command line arguments
CONCURRENT_CALLS=""
CALL_DURATION_SECONDS=""
DELAY_BETWEEN_CALLS_MS=""

for arg in "$@"; do
    case $arg in
        --concurrent-calls=*)
            CONCURRENT_CALLS="${arg#*=}"
            ;;
        --call-duration-seconds=*)
            CALL_DURATION_SECONDS="${arg#*=}"
            ;;
        --delay-between-calls-ms=*)
            DELAY_BETWEEN_CALLS_MS="${arg#*=}"
            ;;
        *)
            echo "Unknown argument: $arg"
            echo "Usage: $0 [--concurrent-calls=N] [--call-duration-seconds=N] [--delay-between-calls-ms=N]"
            exit 1
            ;;
    esac
done

# Load environment variables from .env file
if [ -f ".env" ]; then
    echo "Loading environment variables from .env file"
    source .env
else
    echo "No .env file found, using defaults"
fi

# Create necessary directories
mkdir -p bin logs reports

# Export environment variables with fallbacks
export ASTERISK_HOST=${ASTERISK_HOST:-localhost}
export ASTERISK_PORT=${ASTERISK_PORT:-8088}
export ASTERISK_USERNAME=${ASTERISK_USERNAME:-ari}
export ASTERISK_PASSWORD=${ASTERISK_PASSWORD:-ari}
export APP_NAME=${APP_NAME:-ari-app}
export LOAD_TEST_ENDPOINT=${LOAD_TEST_ENDPOINT:-Local/echo@ari-context}
export LOAD_TEST_CONCURRENT_CALLS=${LOAD_TEST_CONCURRENT_CALLS:-10}
export LOAD_TEST_CALL_DURATION_SECONDS=${LOAD_TEST_CALL_DURATION_SECONDS:-30}
export LOAD_TEST_REPORT=${LOAD_TEST_REPORT:-reports/continuous_load_test_report.json}
export METRICS_INTERVAL_SEC=${METRICS_INTERVAL_SEC:-5}

echo "Configuration:"
echo "  ASTERISK_HOST: $ASTERISK_HOST"
echo "  ASTERISK_PORT: $ASTERISK_PORT"
echo "  APP_NAME: $APP_NAME"
echo "  LOAD_TEST_ENDPOINT: $LOAD_TEST_ENDPOINT"
echo "  LOAD_TEST_CONCURRENT_CALLS: $LOAD_TEST_CONCURRENT_CALLS"
echo "  LOAD_TEST_CALL_DURATION_SECONDS: $LOAD_TEST_CALL_DURATION_SECONDS"
echo "  Running in Docker: $(is_running_in_docker && echo "Yes" || echo "No")"

# Override with command line arguments if provided
if [ -n "$CONCURRENT_CALLS" ]; then
    export LOAD_TEST_CONCURRENT_CALLS=$CONCURRENT_CALLS
fi

if [ -n "$CALL_DURATION_SECONDS" ]; then
    export LOAD_TEST_CALL_DURATION_SECONDS=$CALL_DURATION_SECONDS
fi

if [ -n "$DELAY_BETWEEN_CALLS_MS" ]; then
    export DELAY_BETWEEN_CALLS_MS=$DELAY_BETWEEN_CALLS_MS
else
    export DELAY_BETWEEN_CALLS_MS=100
fi

# Build the continuous load test
echo ""
echo "Building continuous load test..."
go build -buildvcs=false -o bin/continuous-load-test ./cmd/continuous_load_test

echo "Continuous load test built successfully"

# Function to check if ARI service is responding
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

# Check if running in Docker
if is_running_in_docker; then
    echo "Running in Docker - services should already be started by entrypoint"
    echo "Checking if ARI service is running..."
    if ! check_service "http://localhost:9090/health" "ARI Service"; then
        echo "Error: ARI Service is not responding"
        exit 1
    fi
else
    # For local testing, you would need to ensure services are running
    echo "Note: Make sure ARI service is running before starting the continuous test"
    echo "You can start it with: ./bin/ari-service"
fi

echo ""
echo "Starting continuous load test with:"
echo "  Concurrent calls: $LOAD_TEST_CONCURRENT_CALLS"
echo "  Call duration: $LOAD_TEST_CALL_DURATION_SECONDS seconds"
echo "  Delay between calls: $DELAY_BETWEEN_CALLS_MS ms"
echo ""
echo "Press Ctrl+C to stop the test"
echo ""

# Run the continuous load test
./bin/continuous-load-test \
    --concurrent-calls=$LOAD_TEST_CONCURRENT_CALLS \
    --call-duration-seconds=$LOAD_TEST_CALL_DURATION_SECONDS \
    --delay-between-calls-ms=$DELAY_BETWEEN_CALLS_MS \
    --report-file=$LOAD_TEST_REPORT

echo ""
echo "Continuous load test completed"
echo "Report saved to: $LOAD_TEST_REPORT"