#!/bin/bash
set -e

# Function to wait for Asterisk to be ready
wait_for_asterisk() {
    local timeout=30
    local count=0
    
    echo "Waiting for Asterisk to start..."
    while ! asterisk -rx "core show version" > /dev/null 2>&1; do
        count=$((count + 1))
        if [ $count -gt $timeout ]; then
            echo "Asterisk failed to start within $timeout seconds"
            return 1
        fi
        echo "Waiting for Asterisk... ($count/$timeout)"
        sleep 1
    done
    
    echo "Asterisk is running"
    return 0
}

# Function to configure ARI modules
configure_ari() {
    echo "Checking ARI modules..."
    
    # Verify ARI is loaded
    if asterisk -rx "module show like res_ari" | grep -q "res_ari.so"; then
        echo "ARI modules loaded successfully"
    else
        echo "Warning: ARI modules may not be loaded properly"
    fi
}

# If we're running the default command (no arguments), start the full service
if [ $# -eq 0 ]; then
    # Start Asterisk
    echo "Starting Asterisk..."
    service asterisk start

    # Wait for Asterisk to be ready
    if ! wait_for_asterisk; then
        echo "Failed to start Asterisk"
        # Check Asterisk logs for more details
        if [ -f "/var/log/asterisk/messages" ]; then
            echo "Asterisk logs:"
            tail -20 /var/log/asterisk/messages
        fi
        exit 1
    fi

    # Configure ARI modules
    configure_ari

    # Build the application if not already built
    if [ ! -f "bin/ari-service" ] || [ ! -f "bin/echo-server" ] || [ ! -f "bin/load-test" ] || [ ! -f "bin/load-test-new" ]; then
        echo "Building application..."
        go build -o bin/ari-service ./cmd/ari-service
        go build -o bin/echo-server ./cmd/echo
        go build -o bin/load-test ./cmd/load_test
        go build -o bin/load-test-new ./cmd/load_test_new
    fi

    # Start the echo server in the background
    echo "Starting echo server..."
    ./bin/echo-server > logs/echo-server.log 2>&1 &
    echo "Echo server started"

    echo "Starting ARI service..."
    # Run the ARI service in a loop to prevent container shutdown
    while true; do
        ./bin/ari-service
        echo "ARI service exited with code $?. Restarting in 5 seconds..."
        sleep 5
    done
else
    # If arguments are provided, execute them directly
    # But first start Asterisk if needed
    if [[ "$*" == *"asterisk"* ]] || [[ "$*" == *"ari"* ]]; then
        echo "Starting Asterisk..."
        service asterisk start
        sleep 3
        
        # Configure ARI modules
        configure_ari
    fi
    
    # Execute the provided command
    exec "$@"
fi