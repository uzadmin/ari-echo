#!/bin/bash

# Script to run Docker tests with specific environment variables

set -e

echo "=== Docker Load Test Runner with Runtime Environment Variables ==="

# Default values
CALLS=10
DURATION=60
CALL_DURATION=30

# Parse command line arguments
while [[ $# -gt 0 ]]; do
    case $1 in
        --calls)
            CALLS="$2"
            shift 2
            ;;
        --duration)
            DURATION="$2"
            shift 2
            ;;
        --call-duration)
            CALL_DURATION="$2"
            shift 2
            ;;
        --help)
            echo "Usage: $0 [options]"
            echo "Options:"
            echo "  --calls N          Number of concurrent calls (default: 10)"
            echo "  --duration N       Test duration in seconds (default: 60)"
            echo "  --call-duration N  Call duration in seconds (default: 30)"
            echo "  --help             Show this help message"
            exit 0
            ;;
        *)
            echo "Unknown option: $1"
            echo "Use --help for usage information"
            exit 1
            ;;
    esac
done

echo "Configuration:"
echo "  Concurrent Calls: $CALLS"
echo "  Test Duration: $DURATION seconds"
echo "  Call Duration: $CALL_DURATION seconds"

# Stop any existing containers
echo "Stopping any existing containers..."
docker-compose down 2>/dev/null || true

# Start services with specified environment variables
echo "Starting services with environment variables..."
LOAD_TEST_CONCURRENT_CALLS=$CALLS \
LOAD_TEST_DURATION_SECONDS=$DURATION \
LOAD_TEST_CALL_DURATION_SECONDS=$CALL_DURATION \
docker-compose up -d

# Wait for services to be ready
echo "Waiting for services to be ready..."
sleep 10

# Check if services are running
if ! docker-compose ps | grep -q "Up"; then
    echo "Error: Services failed to start"
    docker-compose logs
    exit 1
fi

echo "Services are running"

# Run the load test
echo "Running load test..."
timeout $((DURATION + 60)) docker-compose exec asterisk bash -c "cd /app && ./bin/load-test-new"

# Check metrics
echo "Checking final metrics..."
docker-compose exec asterisk curl -s http://localhost:9090/metrics | jq '.'

# Check logs
echo "Checking service logs..."
docker-compose exec asterisk tail -20 /app/logs/ari-service.log

# Stop services
echo "Stopping services..."
docker-compose down

echo "Test completed successfully!"