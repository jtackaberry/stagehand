// Package tv holds the domain value types shared across the program.
//
// It has no dependencies and no behaviour beyond what these values mean. Anything that needs
// I/O, configuration or a database belongs somewhere else.
package tv

import (
	"encoding/json"
	"fmt"
)

// SeriesStatus says where a series is in its life.
//
// Stored in the database as an integer, and the values are fixed rather than incidental: they
// match what the previous system wrote, so a database can be read either way round while this
// one is being brought up.
type SeriesStatus int

const (
	SeriesStatusUnknown   SeriesStatus = 0
	SeriesStatusRunning   SeriesStatus = 1
	SeriesStatusEnded     SeriesStatus = 2
	SeriesStatusSuspended SeriesStatus = 3
)

// String names the status.
func (s SeriesStatus) String() string {
	switch s {
	case SeriesStatusRunning:
		return "running"
	case SeriesStatusEnded:
		return "ended"
	case SeriesStatusSuspended:
		return "suspended"
	default:
		return "unknown"
	}
}

// MarshalJSON writes the name rather than the number.
//
// The number is what the database column holds, and it is meaningless anywhere else. JSON is
// read by people and by other programs, both of which are better served by "ended" than by 2.
func (s SeriesStatus) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.String())
}

// UnmarshalJSON reads what MarshalJSON writes, so the representation round-trips rather than
// being a one-way display convenience.
func (s *SeriesStatus) UnmarshalJSON(data []byte) error {
	var name string
	if err := json.Unmarshal(data, &name); err != nil {
		return err
	}
	switch name {
	case "running":
		*s = SeriesStatusRunning
	case "ended":
		*s = SeriesStatusEnded
	case "suspended":
		*s = SeriesStatusSuspended
	case "unknown":
		*s = SeriesStatusUnknown
	default:
		return fmt.Errorf("tv: %q is not a series status", name)
	}
	return nil
}
