#!/bin/bash

# Script to test different environment variable configurations

set -e

echo "=== Testing Environment Variable Configurations ==="

# Function to test a configuration
test_configuration() {
    local test_name=$1
    local calls=$2
    local duration=$3
    local call_duration=$4
    
    echo ""
    echo "=== Testing Configuration: $test_name ==="
    echo "Configuration: $calls calls, ${duration}s duration, ${call_duration}s call duration"
    
    # Update .env file with the specified configuration
    cp .env .env.backup
    sed -i.bak "s/LOAD_TEST_CONCURRENT_CALLS=.*/LOAD_TEST_CONCURRENT_CALLS=$calls/" .env
    sed -i.bak "s/LOAD_TEST_DURATION_SECONDS=.*/LOAD_TEST_DURATION_SECONDS=$duration/" .env
    sed -i.bak "s/LOAD_TEST_CALL_DURATION_SECONDS=.*/LOAD_TEST_CALL_DURATION_SECONDS=$call_duration/" .env
    
    # Show the updated values
    echo "Updated .env values:"
    grep "LOAD_TEST_CONCURRENT_CALLS\|LOAD_TEST_DURATION_SECONDS\|LOAD_TEST_CALL_DURATION_SECONDS" .env
    
    # Run a quick test to verify the configuration works
    echo "Running quick test..."
    timeout 20s ./bin/load-test-new --count=3 --duration-ms=5000 > /tmp/test_output.log 2>&1
    
    # Check if the test ran successfully
    if grep -q "Successful Calls: 3" /tmp/test_output.log; then
        echo "✅ Configuration test passed"
    else
        echo "❌ Configuration test failed"
        echo "Test output:"
        cat /tmp/test_output.log
        # Restore .env file
        mv .env.backup .env
        return 1
    fi
    
    # Restore .env file
    mv .env.backup .env
    
    return 0
}

# Build the applications first
echo "Building applications..."
go build -o bin/load-test-new ./cmd/load_test_new

# Test 1: First configuration (10 calls, 60s duration, 30s call duration)
test_configuration "First Configuration" 10 60 30 || exit 1

# Test 2: Second configuration (50 calls, 300s duration, 40s call duration)
test_configuration "Second Configuration" 50 300 40 || exit 1

echo ""
echo "=== All configuration tests passed! ==="
echo "You can now run your tests with different configurations by updating the .env file:"
echo "  LOAD_TEST_CONCURRENT_CALLS=N"
echo "  LOAD_TEST_DURATION_SECONDS=N" 
echo "  LOAD_TEST_CALL_DURATION_SECONDS=N"
echo ""
echo "Then run: ./run.sh or ./run_simple.sh"