#!/bin/bash

# Script to run tests with specific configurations

set -e

echo "=== Run Tests with Specific Configuration ==="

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

# Backup current .env file
cp .env .env.backup

# Update .env file with the specified configuration
sed -i.bak "s/LOAD_TEST_CONCURRENT_CALLS=.*/LOAD_TEST_CONCURRENT_CALLS=$CALLS/" .env
sed -i.bak "s/LOAD_TEST_DURATION_SECONDS=.*/LOAD_TEST_DURATION_SECONDS=$DURATION/" .env
sed -i.bak "s/LOAD_TEST_CALL_DURATION_SECONDS=.*/LOAD_TEST_CALL_DURATION_SECONDS=$CALL_DURATION/" .env

# Show the updated values
echo "Updated .env values:"
grep "LOAD_TEST_CONCURRENT_CALLS\|LOAD_TEST_DURATION_SECONDS\|LOAD_TEST_CALL_DURATION_SECONDS" .env

# Run the test
echo "Running test..."
./run.sh

# Restore original .env file
mv .env.backup .env

echo "Test completed successfully!"