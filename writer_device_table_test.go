package erofs

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/erofs/go-erofs/internal/disk"
)

func TestWriterDeviceTableAbsoluteOffset(t *testing.T) {
	for _, devices := range [][]uint64{nil, {16384}, {16384, 1}, {2, 3, 4}} {
		writer := &erofsWriter{blockSize: 4096, devices: devices}
		var output bytes.Buffer
		if err := writer.writeBlock0(&output); err != nil {
			t.Fatal(err)
		}
		image := output.Bytes()
		sb := image[disk.SuperBlockOffset : disk.SuperBlockOffset+disk.SizeSuperBlock]
		count := int(binary.LittleEndian.Uint16(sb[86:88]))
		slot := int(binary.LittleEndian.Uint16(sb[88:90]))
		if count != len(devices) {
			t.Fatalf("device count %d want %d", count, len(devices))
		}
		if count == 0 {
			if slot != 0 {
				t.Fatalf("no devices but slot %d", slot)
			}
			continue
		}
		offset := slot * disk.SizeDeviceSlot
		if offset != disk.SuperBlockOffset+disk.SizeSuperBlock {
			t.Fatalf("declared device offset %d points to wrong area", offset)
		}
		for i, blocks := range devices {
			actual := binary.LittleEndian.Uint32(image[offset+i*disk.SizeDeviceSlot+64 : offset+i*disk.SizeDeviceSlot+68])
			if uint64(actual) != blocks {
				t.Fatalf("device %d blocks %d want %d", i, actual, blocks)
			}
		}
	}
}
