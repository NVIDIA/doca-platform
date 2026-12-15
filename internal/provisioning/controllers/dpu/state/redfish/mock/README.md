# Redfish Mock Server

This package provides a minimal mock Redfish server for testing DPU discovery functionality. The mock server implements the essential Redfish API endpoints used by the DPU discovery crawler.

## Features

- **Core Discovery Support**: Implements endpoints needed for DPU discovery
- **Realistic Responses**: Returns proper Redfish JSON responses with correct OData annotations
- **TLS Support**: Runs with TLS for realistic testing scenarios
- **Configurable**: Supports custom passwords

## Supported Endpoints

### Core Redfish Services
- `/redfish/v1/` - Root service (used for BMC identification)
- `/redfish/v1/Chassis/Card1` - Chassis information (used for serial number and part number)

## Usage

### Basic Usage

```go
package main

import (
    "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/mock"
    "k8s.io/klog/v2"
)

func main() {
    // Create and start the mock server
    server, err := mock.CreateMockRedfishServer("testpassword")
    if err != nil {
        klog.Fatalf("Failed to create mock server: %v", err)
    }
    defer server.Stop()

    klog.Infof("Mock server started at: %s", server.URL())

    // Get a client connected to the mock server
    client, err := server.GetClient()
    if err != nil {
        klog.Fatalf("Failed to create client: %v", err)
    }

    // Use the client for testing
    resp, err := client.GetRootService()
    if err != nil {
        klog.Fatalf("Failed to get root service: %v", err)
    }
    klog.Infof("Root service response: %d", resp.StatusCode())
}
```

### Integration Testing

```go
func TestDPUDiscovery(t *testing.T) {
    // Start mock server
    server, err := mock.CreateMockRedfishServer("testpass")
    if err != nil {
        t.Fatalf("Failed to create mock server: %v", err)
    }
    defer server.Stop()

    // Configure your test to use the mock server URL
    mockServerURL := server.URL()
    
    // Your test logic here...
}
```

### Custom Configuration

```go
// Custom password
server, err := mock.CreateMockRedfishServer("custompassword")
if err != nil {
    log.Fatalf("Failed to create mock server: %v", err)
}
defer server.Stop()

// Default configuration (0penBmc)
server, err := mock.CreateMockRedfishServer("")
if err != nil {
    log.Fatalf("Failed to create mock server: %v", err)
}
defer server.Stop()
```

## Mock Server Behavior

### Discovery Process

The mock server supports the DPU discovery process by:

1. **Root Service**: Returns Redfish root service information to identify BMCs
2. **Chassis Information**: Provides serial number and part number for DPU identification

### Response Format

All responses follow the Redfish specification with:

- Proper OData annotations (`@odata.context`, `@odata.id`, `@odata.type`)
- Correct HTTP status codes
- JSON content type headers
- Realistic data structures

### UEFI Menu Password

The mock models the DPU UEFI menu password as BF3 and BF4 BMCs handle it:

- **BF3**: `PATCH Bios/Settings` with `CurrentUefiPassword` and `UefiPassword` stages a change, and `GET Bios/Settings` shows it in clear text until the next Arm boot. The boot applies the change only when the current password matches and the new one has 12 to 64 characters; either way it consumes it. `GET Bios` lists both attributes empty, with a `DateTime` that changes at each boot.
- **BF4**: `Bios.ChangePassword` for `ArmBios` checks the old password, the length (15 to 25) and ASCII, but not the character classes. From a 200 on, the BMC treats the new password as current; the UEFI applies it at the next Arm boot. A second change while one waits replaces it, and a refused change (wrong old password, length or ASCII) cancels it. Refusals of a wrong old password, a length, another `PasswordName` or a BMC that needs a UEFI boot first use the 401 `ResourceAtUriUnauthorized` form a BF4 BMC answers with or, after `SetUEFIPasswordDocumentedErrors(true)`, the documented 400 `GeneralError` form. A non-ASCII new password always gets 400 `PropertyValueFormatError`.
- **CMX**: no `Bios.ChangePassword` action (404). BF3 answers it with 500.
- A `Bios/Settings` PATCH with UEFI password attributes gets 400 `PropertyUnknown` on BF4 and CMX, and on BF3 until the UEFI has booted after a BMC factory reset.
- Arm boots through the system, chassis and SoC resets apply or consume a staged change. A BMC factory reset drops a staged change and the BMC's UEFI password state until the UEFI boots again (BF4 answers "UEFI must set password first"); the UEFI keeps its password.
- Every Arm boot dates itself: on BF3 in the `Bios` `DateTime` attribute, on BF4 in `BootProgress.LastStateTime` of the system. Before the first boot a BF4 reports a date in 1970, as a BF3 always does.

## Testing

Run the tests to verify the mock server functionality:

```bash
go test ./internal/provisioning/controllers/dpu/state/redfish/mock/ -v
```

## Integration with DPU Discovery

The mock server can be integrated with the DPU discovery crawler by:

1. **Replacing BMC IP**: Use the mock server URL instead of real BMC IP
2. **Authentication**: Use the configured password for authentication
3. **TLS Configuration**: The mock server uses TLS with self-signed certificates

## Example Test Scenarios

### Basic DPU Discovery
```go
// Test DPU discovery with mock server
func TestDPUDiscovery(t *testing.T) {
    server, _ := mock.CreateMockRedfishServer("testpass")
    defer server.Stop()
    
    client, _ := server.GetClient()
    
    // Test root service
    resp, err := client.GetRootService()
    if err != nil {
        t.Fatalf("Root service failed: %v", err)
    }
    
    if resp.StatusCode() != 200 {
        t.Errorf("Expected 200, got %d", resp.StatusCode())
    }
    
    // Test chassis information
    resp, chassisInfo, err := client.GetChassis()
    if err != nil {
        t.Fatalf("Chassis info failed: %v", err)
    }
    
    if chassisInfo.SerialNumber == "" {
        t.Error("Expected serial number")
    }
    
    if chassisInfo.PartNumber == "" {
        t.Error("Expected part number")
    }
}
```

## Server Information

### Network Details

The mock server provides methods to get network information:

```go
server, _ := mock.CreateMockRedfishServer("testpass")
defer server.Stop()

// Get server details
url := server.URL()
ip := server.GetIPAddress()
port := server.GetPort()
address := server.GetAddress()

fmt.Printf("Server URL: %s\n", url)
fmt.Printf("Server IP: %s\n", ip)
fmt.Printf("Server Port: %d\n", port)
fmt.Printf("Server Address: %s\n", address)
```

## Troubleshooting

### Common Issues

1. **TLS Certificate Errors**: The mock server uses self-signed certificates. Ensure your client is configured to skip verification for testing.

2. **Connection Refused**: Make sure the mock server is started before attempting to connect.

3. **Authentication Failures**: Verify the password matches what was configured when creating the server.

### Debugging

Enable debug logging to see server requests:

```go
import "k8s.io/klog/v2"

// Set log level
klog.InitFlags(nil)
flag.Set("v", "4") // Enable debug logging
```

## API Reference

### CreateMockRedfishServer

Creates and starts a mock Redfish server.

```go
func CreateMockRedfishServer(password string) (*RedfishMockServer, error)
```

**Parameters:**
- `password`: BMC password (defaults to "0penBmc" if empty)

**Returns:**
- `*RedfishMockServer`: The mock server instance
- `error`: Any error that occurred during creation

### RedfishMockServer Methods

#### Start()
Starts the mock server with TLS.

#### Stop()
Stops the mock server and cleans up resources.

#### URL() string
Returns the server URL.

#### GetClient() (*client.Client, error)
Returns a configured Redfish client connected to the mock server.

#### GetIPAddress() string
Returns the IP address of the mock server.

#### GetPort() int
Returns the port number of the mock server.

#### GetAddress() string
Returns the full address (IP:port) of the mock server.

#### SetUEFIPassword(password string)
Sets the password the UEFI holds, as if an operator had set it in the UEFI menu. Drops any staged change.

#### GetUEFIPassword() string
Returns the password the UEFI holds: the one its menu accepts, not a staged one. A BF4 that has never had a password returns "".

#### SetUEFIPasswordDocumentedErrors(documented bool)
Makes BF4 `Bios.ChangePassword` refuse with the documented 400 `GeneralError` form instead of the 401 `ResourceAtUriUnauthorized` form a BF4 BMC answers with.

#### BootArm()
Models an Arm boot that does not go through Redfish, such as a reboot from the DPU OS: the UEFI applies or consumes a staged change, and the boot is dated.

#### ResetUEFIPasswordState()
Applies what a BMC factory reset does to the UEFI password state, without the rest of the reset: the staged change is dropped, and until the next Arm boot a BF3 BMC lists no UEFI password attribute and a BF4 BMC answers "UEFI must set password first".

#### SetUEFIClock(now func() time.Time)
Sets the clock that dates Arm boots (the BF3 `DateTime`, the BF4 `LastStateTime`), so that a test can put a boot after a change it staged.

#### FailNextUEFIPasswordChange(status int, apply bool)
Makes the next UEFI password change, a BF4 `Bios.ChangePassword` or a `Bios/Settings` PATCH with UEFI password attributes, answer `status` with an empty body. With `apply`, the mock first handles the change as usual, as a BMC whose answer is lost does; without it, the change is dropped.

#### UEFIPasswordChangeRequests() int
Returns how many UEFI password changes the mock received.

## Contributing

When adding new endpoints or modifying existing ones:

1. Follow the Redfish specification for response format
2. Include proper OData annotations
3. Add corresponding tests
4. Update this documentation

## License

This code is licensed under the Apache License, Version 2.0. 