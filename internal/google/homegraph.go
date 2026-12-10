package google

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
)

// homeGraphURL is the gRPC method the Google Home app reads the account's
// homes and devices with (StructuresService/GetHomeGraph).
const homeGraphURL = "https://googlehomefoyer-pa.googleapis.com/google.internal.home.foyer.v1.StructuresService/GetHomeGraph"

const cameraTrait = "action.devices.traits.CameraStream"

// Device is a device in the account's home graph.
type Device struct {
	// ID is the device's Nest ID (agent_info.unique_id), used in the camera
	// endpoints.
	ID     string
	Name   string
	Type   string
	Model  string
	Traits []string
}

// IsNestCamera reports whether the Nest camera endpoints can serve this
// device: a camera (or doorbell) made by Nest.
func (d Device) IsNestCamera() bool {
	if d.ID == "" || !strings.Contains(d.Model, "Nest") {
		return false
	}
	for _, t := range d.Traits {
		if t == cameraTrait {
			return true
		}
	}
	return false
}

// HomeGraph reads the devices of every home of the account.
func (a *Auth) HomeGraph(ctx context.Context, client *http.Client) ([]Device, error) {
	body, err := a.homeGraphRequest(ctx, client)
	var unauth *grpcError
	if errors.As(err, &unauth) && unauth.code == grpcUnauthenticated {
		a.Invalidate(ScopeHome)
		body, err = a.homeGraphRequest(ctx, client)
	}
	if err != nil {
		return nil, err
	}
	return ParseHomeGraph(body)
}

const grpcUnauthenticated = "16"

type grpcError struct {
	code    string
	message string
}

func (e *grpcError) Error() string {
	return fmt.Sprintf("home graph: gRPC status %s: %s", e.code, e.message)
}

func (a *Auth) homeGraphRequest(ctx context.Context, client *http.Client) ([]byte, error) {
	token, err := a.AccessToken(ctx, ScopeHome)
	if err != nil {
		return nil, err
	}
	// An empty GetHomeGraphRequest: its two string fields are empty, so the
	// message has no bytes; the gRPC frame is the 5 byte header only.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, homeGraphURL, bytes.NewReader(make([]byte, 5)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("TE", "trailers")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("home graph: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("home graph: %w", err)
	}
	status := resp.Header.Get("Grpc-Status")
	message := resp.Header.Get("Grpc-Message")
	if status == "" {
		status, message = resp.Trailer.Get("Grpc-Status"), resp.Trailer.Get("Grpc-Message")
	}
	if status != "" && status != "0" {
		return nil, &grpcError{code: status, message: message}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("home graph: HTTP %d", resp.StatusCode)
	}
	if len(data) < 5 {
		return nil, errors.New("home graph: empty response")
	}
	if data[0] != 0 {
		return nil, errors.New("home graph: compressed response not supported")
	}
	n := binary.BigEndian.Uint32(data[1:5])
	if int(n) > len(data)-5 {
		return nil, errors.New("home graph: truncated response")
	}
	return data[5 : 5+n], nil
}

// ParseHomeGraph reads the devices from a GetHomeGraphResponse. Only the
// fields the agent needs are decoded (field numbers from the community
// ghome-foyer-api definitions):
//
//	GetHomeGraphResponse.home      = 2 (one per home)
//	Home.devices                   = 7
//	Device.device_info             = 1 -> agent_info = 2 -> unique_id = 2
//	Device.device_name             = 4
//	Device.device_type             = 6
//	Device.traits                  = 7 (repeated)
//	Device.hardware                = 17 -> model = 2
func ParseHomeGraph(b []byte) ([]Device, error) {
	var devices []Device
	err := eachField(b, func(num protowire.Number, typ protowire.Type, v []byte) error {
		if num != 2 || typ != protowire.BytesType {
			return nil
		}
		return eachField(v, func(num protowire.Number, typ protowire.Type, v []byte) error {
			if num != 7 || typ != protowire.BytesType {
				return nil
			}
			d, err := parseDevice(v)
			if err != nil {
				return err
			}
			devices = append(devices, d)
			return nil
		})
	})
	return devices, err
}

func parseDevice(b []byte) (Device, error) {
	var d Device
	err := eachField(b, func(num protowire.Number, typ protowire.Type, v []byte) error {
		if typ != protowire.BytesType {
			return nil
		}
		switch num {
		case 1: // device_info
			return eachField(v, func(num protowire.Number, typ protowire.Type, v []byte) error {
				if num != 2 || typ != protowire.BytesType {
					return nil
				}
				return eachField(v, func(num protowire.Number, typ protowire.Type, v []byte) error {
					if num == 2 && typ == protowire.BytesType {
						d.ID = string(v)
					}
					return nil
				})
			})
		case 4:
			d.Name = string(v)
		case 6:
			d.Type = string(v)
		case 7:
			d.Traits = append(d.Traits, string(v))
		case 17: // hardware
			return eachField(v, func(num protowire.Number, typ protowire.Type, v []byte) error {
				if num == 2 && typ == protowire.BytesType {
					d.Model = string(v)
				}
				return nil
			})
		}
		return nil
	})
	return d, err
}

// eachField calls fn for every field of a protobuf message; v is the raw
// payload of length-delimited fields and nil otherwise.
func eachField(b []byte, fn func(num protowire.Number, typ protowire.Type, v []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return fmt.Errorf("home graph: %w", protowire.ParseError(n))
		}
		b = b[n:]
		var v []byte
		if typ == protowire.BytesType {
			v, n = protowire.ConsumeBytes(b)
		} else {
			n = protowire.ConsumeFieldValue(num, typ, b)
		}
		if n < 0 {
			return fmt.Errorf("home graph: %w", protowire.ParseError(n))
		}
		b = b[n:]
		if err := fn(num, typ, v); err != nil {
			return err
		}
	}
	return nil
}
