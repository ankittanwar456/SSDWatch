package main

import (
	"bytes"
	"encoding/binary"
	"strconv"
)

// Storage bus types from STORAGE_DEVICE_DESCRIPTOR.BusType.
const (
	busType1394              = 0x4
	busTypeUSB               = 0x7
	busTypeSD                = 0xC
	busTypeMMC               = 0xD
	busTypeVirtual           = 0xE
	busTypeFileBackedVirtual = 0xF
)

// driveIdentity is what tells two drives apart; serial numbers are optional.
type driveIdentity struct {
	model, serial string
	bus           uint32
}

func (d driveIdentity) matches(desc []byte) bool {
	return string(descriptorField(desc, 16)) == d.model && string(descriptorField(desc, 24)) == d.serial &&
		binary.LittleEndian.Uint32(desc[28:32]) == d.bus
}

func (d driveIdentity) key() string {
	return d.model + "|" + d.serial + "|" + strconv.FormatUint(uint64(d.bus), 10)
}

// descriptorField reads the NUL-terminated ASCII field whose offset is stored
// at byte offsetAt of a storage descriptor.
func descriptorField(desc []byte, offsetAt int) []byte {
	offset := binary.LittleEndian.Uint32(desc[offsetAt : offsetAt+4])
	if offset == 0 || int(offset) >= len(desc) {
		return nil
	}
	field := desc[offset:]
	if end := bytes.IndexByte(field, 0); end >= 0 {
		field = field[:end]
	}
	return bytes.TrimSpace(field)
}
