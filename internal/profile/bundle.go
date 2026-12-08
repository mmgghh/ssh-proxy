package profile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	BundleVersion  = 1
	MaxBundleBytes = 16 << 20
)

// Bundle contains saved profiles for transport between daemon instances.
type Bundle struct {
	Version  int       `json:"version"`
	Profiles []Profile `json:"profiles"`
}

func DecodeBundle(in io.Reader) (Bundle, error) {
	data, err := io.ReadAll(io.LimitReader(in, MaxBundleBytes+1))
	if err != nil {
		return Bundle{}, err
	}
	if len(data) > MaxBundleBytes {
		return Bundle{}, errors.New("profile file exceeds 16 MiB; use smaller exports")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var bundle Bundle
	if err := decoder.Decode(&bundle); err != nil {
		return Bundle{}, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Bundle{}, errors.New("profile file must contain one JSON object")
	}
	return bundle, bundle.Validate()
}

func (b Bundle) Validate() error {
	if b.Version != BundleVersion {
		return fmt.Errorf("unsupported profile file version %d", b.Version)
	}
	if b.Profiles == nil {
		return errors.New("profile file must contain a profiles array")
	}
	return (State{Version: CurrentVersion, Profiles: b.Profiles}).Validate()
}
