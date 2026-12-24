package main

import (
	"encoding/binary"
	"testing"
)

// descriptor builds a STORAGE_DEVICE_DESCRIPTOR with the fields the watcher reads.
func descriptor(model, serial string, bus uint32) []byte {
	d := make([]byte, 64)
	binary.LittleEndian.PutUint32(d[28:32], bus)
	put := func(offsetAt int, s string) {
		if s == "" {
			return
		}
		binary.LittleEndian.PutUint32(d[offsetAt:offsetAt+4], uint32(len(d)))
		d = append(d, s...)
		d = append(d, 0)
	}
	put(16, model)
	put(24, serial)
	return d
}

func TestDriveIdentityWithoutSerial(t *testing.T) {
	a := driveIdentity{model: "Stick A", bus: busTypeUSB}
	if !a.matches(descriptor("Stick A ", "", busTypeUSB)) {
		t.Fatal("same drive must match")
	}
	if a.matches(descriptor("Stick B", "", busTypeUSB)) {
		t.Fatal("drives with no serial but different models must differ")
	}
	if a.matches(descriptor("Stick A", "", busTypeSD)) {
		t.Fatal("same model on another bus must differ")
	}
	if a.key() == (driveIdentity{model: "Stick B", bus: busTypeUSB}).key() {
		t.Fatal("keys must differ")
	}
}
