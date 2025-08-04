#!/bin/bash

# Test script to demonstrate collector API functionality
# Run this after starting the collector in service mode

echo "=== Collector API Test ==="
echo

# Check if collector API is running
echo "1. Testing API health..."
curl -s http://localhost:8080/api/v1/health | jq .
echo

# List available endpoints
echo "2. Listing available endpoints..."
curl -s http://localhost:8080/api/v1/ | jq .
echo

# Trigger manual collection
echo "3. Triggering manual collection..."
curl -X POST http://localhost:8080/api/v1/collect | jq .
echo

echo "4. Check collector logs to see collection progress..."
echo
echo "=== Test Complete ==="
