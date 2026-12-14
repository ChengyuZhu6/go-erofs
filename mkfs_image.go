package erofs

import (
	"encoding/binary"
	"fmt"
	"io"
	"path"

	"github.com/erofs/go-erofs/internal/builder"
	"github.com/erofs/go-erofs/internal/disk"
)

// Metadata-first images may have payload after metadata; read only requested spans.
func newMetaReader(ra io.ReaderAt, totalBytes int64) func(int64, int) []byte {
	return func(off int64, size int) []byte {
		if off < 0 || size < 0 || off > totalBytes || int64(size) > totalBytes-off || size > maxChunkIndexBytes {
			return nil
		}
		buf := make([]byte, size)
		if n, err := ra.ReadAt(buf, off); err != nil || n != size {
			return nil
		}
		return buf
	}
}

// imgQEntry is a BFS queue entry for the image metadata walk.
type imgQEntry struct {
	nid  uint64
	path string
}

// copyFromImage is a fast path for CopyFrom when the source is an *image.
// Parse inode metadata directly while keeping external file payloads untouched.
func (fsys *Writer) copyFromImage(img *image) error {
	metaStart := img.metaStartPos()
	totalBytes := int64(img.sb.Blocks) << img.sb.BlkSizeBits
	if totalBytes <= 0 {
		return nil
	}

	blkBits := img.sb.BlkSizeBits
	buildTime := img.sb.BuildTime
	buildTimeNs := img.sb.BuildTimeNs

	at := newMetaReader(img.meta, totalBytes)

	// Shared xattr block address (if present). The at() function
	// will load the block on demand when xattrs are parsed.
	var sharedXattrOff int64
	if img.sb.XattrBlkAddr > 0 {
		sharedXattrOff = int64(img.sb.XattrBlkAddr) << blkBits
	}

	// Pre-allocate based on inode count from superblock.
	inodeCount := int(img.sb.Inos)
	if inodeCount == 0 {
		inodeCount = 64
	}
	queue := make([]imgQEntry, 0, inodeCount)
	queue = append(queue, imgQEntry{nid: uint64(img.sb.RootNid), path: "/"})

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		inodeAddr := metaStart + int64(cur.nid*disk.SizeInodeCompact)
		buf := at(inodeAddr, disk.SizeInodeCompact)
		if len(buf) < disk.SizeInodeCompact {
			return fmt.Errorf("inode %d out of range", cur.nid)
		}

		format := binary.LittleEndian.Uint16(buf[:2])
		layout := uint8((format & 0x0E) >> 1)
		compact := format&0x01 == 0

		if compact && len(buf) < disk.SizeInodeCompact {
			return fmt.Errorf("compact inode %d out of range", cur.nid)
		}
		if !compact {
			buf = at(inodeAddr, disk.SizeInodeExtended)
		}
		if !compact && len(buf) < disk.SizeInodeExtended {
			return fmt.Errorf("extended inode %d out of range", cur.nid)
		}

		var (
			mode    uint16
			uid     uint32
			gid     uint32
			nlink   uint32
			size    uint64
			idata   uint32
			mtime   uint64
			mtimeNs uint32
			xcnt    uint16
			icSize  int
		)

		if compact {
			var ino disk.InodeCompact
			if _, err := binary.Decode(buf[:disk.SizeInodeCompact], binary.LittleEndian, &ino); err != nil {
				return fmt.Errorf("decode compact inode %d: %w", cur.nid, err)
			}
			mode = ino.Mode
			uid = uint32(ino.UID)
			gid = uint32(ino.GID)
			nlink = uint32(ino.Nlink)
			size = uint64(ino.Size)
			idata = ino.InodeData
			mtime = buildTime
			mtimeNs = buildTimeNs
			xcnt = ino.XattrCount
			icSize = disk.SizeInodeCompact
		} else {
			var ino disk.InodeExtended
			if _, err := binary.Decode(buf[:disk.SizeInodeExtended], binary.LittleEndian, &ino); err != nil {
				return fmt.Errorf("decode extended inode %d: %w", cur.nid, err)
			}
			mode = ino.Mode
			uid = ino.UID
			gid = ino.GID
			nlink = ino.Nlink
			size = ino.Size
			idata = ino.InodeData
			mtime = ino.Mtime
			mtimeNs = ino.MtimeNs
			xcnt = ino.XattrCount
			icSize = disk.SizeInodeExtended
		}

		// Parse xattr area.
		xattrSize := 0
		if xcnt > 0 {
			xattrSize = int(xcnt-1)*disk.SizeXattrEntry + disk.SizeXattrBodyHeader
		}
		var xattrs map[string]string
		if xattrSize > 0 {
			xattrAddr := inodeAddr + int64(icSize)
			xb := at(xattrAddr, xattrSize)
			if len(xb) >= xattrSize {
				xattrs = parseXattrsFromBuf(xb[:xattrSize], at, sharedXattrOff, img.getLongPrefix)
			}
		}

		trailingAddr := inodeAddr + int64(icSize) + int64(xattrSize)
		typ := mode & disk.StatTypeMask
		if fsys.copyMerge && cur.path != "/" {
			base := path.Base(cur.path)
			if len(base) > len(whiteoutPrefix) && base[:len(whiteoutPrefix)] == whiteoutPrefix {
				if base == opaqueWhiteout {
					fsys.removeChildren(path.Dir(cur.path))
				} else {
					fsys.remove(path.Join(path.Dir(cur.path), base[len(whiteoutPrefix):]))
				}
				continue
			}
			if typ == disk.StatTypeChrdev && disk.RdevFromMode(mode, idata) == 0 {
				fsys.remove(cur.path)
				continue
			}
			if xattrs["trusted.overlay.opaque"] == "y" {
				fsys.removeChildren(cur.path)
			}
		}

		// Build fsEntry directly, bypassing builder.Entry + add() overhead.
		fe := &fsEntry{
			path:    cur.path,
			mode:    mode,
			uid:     uid,
			gid:     gid,
			mtime:   mtime,
			mtimeNs: mtimeNs,
			size:    size,
			xattrs:  xattrs,
		}
		if typ == disk.StatTypeReg && nlink > 1 {
			fe.hardlinkKey = fmt.Sprintf("erofs:%d:%d", fsys.copyHardlinkSource, cur.nid)
		}
		if nlink > 0 {
			fe.nlink = nlink
			fe.nlinkSet = true
		}
		fe.fileClosed = true
		if fsys.copyMetadataOnly {
			fe.metadataOnly = true
		}

		switch typ {
		case disk.StatTypeDir:
			entries, err := img.directoryEntries(cur.nid)
			if err != nil {
				return fmt.Errorf("read directory nid %d: %w", cur.nid, err)
			}
			for _, entry := range entries {
				childPath := cur.path + "/" + entry.name
				if cur.path == "/" {
					childPath = "/" + entry.name
				}
				queue = append(queue, imgQEntry{nid: entry.nid, path: childPath})
			}

		case disk.StatTypeSymlink:
			if size > 0 {
				var linkData []byte
				if layout == disk.LayoutFlatPlain {
					linkData = make([]byte, size)
					if _, err := img.meta.ReadAt(linkData, int64(idata)<<blkBits); err != nil {
						return fmt.Errorf("read symlink data for nid %d: %w", cur.nid, err)
					}
				} else {
					linkData = at(trailingAddr, int(size))
				}
				if linkData != nil && int(size) <= len(linkData) {
					fe.linkTarget = string(linkData[:size])
				}
			}

		case disk.StatTypeReg:
			if size > 0 && (layout == disk.LayoutCompressedFull || layout == disk.LayoutCompressedCompact) {
				ino := &inode{nid: cur.nid, icsize: int8(icSize), xsize: xattrSize, size: int64(size), inodeLayout: layout}
				ranges, err := (&file{img: img}).encodedRanges(ino)
				if err != nil {
					return fmt.Errorf("compressed inheritance %s: %w", cur.path, err)
				}
				for i := range ranges {
					if ranges[i].Device == 0 {
						return fmt.Errorf("compressed primary device inheritance %s: %w", cur.path, ErrNotImplemented)
					}
					if uint32(ranges[i].Device)+uint32(fsys.copyDeviceID)-1 > uint32(^uint16(0)) {
						return ErrInvalid
					}
					ranges[i].Device += fsys.copyDeviceID - 1
				}
				fe.encodedRanges = ranges
			} else if size > 0 && (layout == disk.LayoutFlatPlain || layout == disk.LayoutChunkBased) {
				ino := &inode{nid: cur.nid, icsize: int8(icSize), xsize: xattrSize, size: int64(size), inodeLayout: layout, inodeData: idata}
				f := &file{img: img}
				ranges := f.buildDataRanges(ino)
				if layout == disk.LayoutChunkBased {
					var err error
					ranges, err = f.buildChunkDataRanges(ino)
					if err != nil {
						return fmt.Errorf("chunk inheritance %s: %w", cur.path, err)
					}
				}
				for i := range ranges {
					if ranges[i].Offset == holeOffset {
						continue
					}
					if ranges[i].Device == 0 {
						return fmt.Errorf("primary device inheritance %s: %w", cur.path, ErrNotImplemented)
					}
					// Image ranges use on-disk device IDs; explicit source ranges are zero-based.
					ranges[i].Device--
				}
				chunks, err := fsys.chunksFromRanges(ranges, int64(size))
				if err != nil {
					return fmt.Errorf("data inheritance %s: %w", cur.path, err)
				}
				fe.chunks = chunks
				fe.contiguous = chunksAreContiguous(chunks, size, blkBits)
			} else if size > 0 && layout == disk.LayoutFlatInline {
				if err := fsys.copyInlineData(img, fe); err != nil {
					return fmt.Errorf("inline data copy %s: %w", cur.path, err)
				}
			}

		case disk.StatTypeChrdev, disk.StatTypeBlkdev:
			fe.rdev = disk.RdevFromMode(mode, idata)
		}

		// Remap inherited chunks only; locally copied data already uses output device IDs.
		if fe.metadataOnly && fsys.copyDeviceID > 0 {
			offset := fsys.copyDeviceID - 1
			for i := range fe.chunks {
				fe.chunks[i].DeviceID += offset
			}
		}

		fsys.retainHardlinkData(fe)

		// Register in the tree.
		if cur.path == "/" {
			// Update root metadata.
			fsys.root.mode = fe.mode
			fsys.root.uid = fe.uid
			fsys.root.gid = fe.gid
			fsys.root.mtime = fe.mtime
			fsys.root.mtimeNs = fe.mtimeNs
			fsys.root.nlink = fe.nlink
			fsys.root.nlinkSet = fe.nlinkSet
			fsys.root.xattrs = fe.xattrs
		} else if existing, ok := fsys.byPath[cur.path]; ok {
			if existing.mode&disk.StatTypeMask == disk.StatTypeDir && mode&disk.StatTypeMask != disk.StatTypeDir {
				fsys.removeSubtree(existing)
				existing.children = nil
			}
			// Preserve parent linkage and surviving directory children.
			savedParent := existing.parent
			savedChildren := existing.children
			*existing = *fe
			existing.parent = savedParent
			existing.children = savedChildren
		} else {
			fsys.addChild(fe)
		}
	}
	return nil
}

func (fsys *Writer) copyInlineData(img *image, e *fsEntry) error {
	src, err := img.Open(e.path[1:])
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	dst := &File{fs: fsys, entry: e}
	if fsys.dataFile != nil && !fsys.compress {
		dst.dataStartOff = fsys.dataOff
		e.dataStartOff = fsys.dataOff
	} else {
		if err := fsys.ensureSpool(); err != nil {
			return err
		}
		e.spoolOff = fsys.spoolOff
		dst.dataStartOff = fsys.spoolOff
	}
	n, err := dst.ReadFrom(src)
	if err != nil {
		return err
	}
	if uint64(n) != e.size {
		return io.ErrUnexpectedEOF
	}
	if err := dst.Close(); err != nil {
		return err
	}
	e.metadataOnly = false
	return nil
}

type imgDirEntry struct {
	nid  uint64
	name string
}

func (img *image) directoryEntries(nid uint64) ([]imgDirEntry, error) {
	d := &dir{file: file{img: img, nid: nid}}
	entries, err := d.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	result := make([]imgDirEntry, 0, len(entries))
	for _, entry := range entries {
		de, ok := entry.(*direntry)
		if !ok {
			return nil, fmt.Errorf("unexpected directory entry type %T", entry)
		}
		result = append(result, imgDirEntry{nid: de.nid, name: de.name})
	}
	return result, nil
}

func appendChunkRun(chunks []builder.Chunk, physicalBlock, count uint64, deviceID uint16) []builder.Chunk {
	const maxChunkBlocks = uint64(^uint16(0))

	for count > 0 {
		if len(chunks) > 0 {
			prev := &chunks[len(chunks)-1]
			sameRun := physicalBlock == builder.NullPhysicalBlock && prev.PhysicalBlock == builder.NullPhysicalBlock
			if physicalBlock != builder.NullPhysicalBlock && prev.PhysicalBlock != builder.NullPhysicalBlock {
				sameRun = prev.DeviceID == deviceID && prev.PhysicalBlock+uint64(prev.Count) == physicalBlock
			}
			if sameRun && uint64(prev.Count) < maxChunkBlocks {
				n := min(count, maxChunkBlocks-uint64(prev.Count))
				prev.Count += uint16(n)
				count -= n
				if physicalBlock != builder.NullPhysicalBlock {
					physicalBlock += n
				}
				continue
			}
		}

		n := min(count, maxChunkBlocks)
		chunks = append(chunks, builder.Chunk{
			PhysicalBlock: physicalBlock,
			Count:         uint16(n),
			DeviceID:      deviceID,
		})
		count -= n
		if physicalBlock != builder.NullPhysicalBlock {
			physicalBlock += n
		}
	}
	return chunks
}

func chunksAreContiguous(chunks []builder.Chunk, fileSize uint64, blkBits uint8) bool {
	if len(chunks) == 0 || fileSize == 0 {
		return false
	}

	deviceID := chunks[0].DeviceID
	expectedBlock := chunks[0].PhysicalBlock
	var coveredBlocks uint64
	for _, chunk := range chunks {
		if chunk.Count == 0 || chunk.PhysicalBlock == builder.NullPhysicalBlock ||
			chunk.DeviceID != deviceID || chunk.PhysicalBlock != expectedBlock {
			return false
		}
		count := uint64(chunk.Count)
		expectedBlock += count
		coveredBlocks += count
	}
	requiredBlocks := ((fileSize - 1) >> blkBits) + 1
	return coveredBlocks >= requiredBlocks
}

// parseXattrsFromBuf parses xattr entries from an in-memory buffer.
// at provides on-demand access to the shared xattr block at sharedOff.
// longPrefix resolves long xattr prefix indexes (NameIndex with high bit set).
func parseXattrsFromBuf(buf []byte, at func(int64, int) []byte, sharedOff int64, longPrefix func(uint8) (string, error)) map[string]string {
	if len(buf) < disk.SizeXattrBodyHeader {
		return nil
	}

	var xh disk.XattrHeader
	if _, err := binary.Decode(buf[:disk.SizeXattrBodyHeader], binary.LittleEndian, &xh); err != nil {
		return nil
	}
	pos := disk.SizeXattrBodyHeader

	xattrs := make(map[string]string)

	// Resolve shared xattr references.
	for i := 0; i < int(xh.SharedCount) && pos+4 <= len(buf); i++ {
		idx := binary.LittleEndian.Uint32(buf[pos : pos+4])
		pos += 4

		if sharedOff == 0 {
			continue
		}
		sharedBlock := at(sharedOff+int64(idx)*4, disk.SizeXattrEntry)
		if sharedBlock == nil || len(sharedBlock) < disk.SizeXattrEntry {
			continue
		}
		var xe disk.XattrEntry
		if _, err := binary.Decode(sharedBlock[:disk.SizeXattrEntry], binary.LittleEndian, &xe); err != nil {
			continue
		}
		entryLen := int(xe.NameLen) + int(xe.ValueLen)
		sharedBlock = at(sharedOff+int64(idx)*4, disk.SizeXattrEntry+entryLen)
		if disk.SizeXattrEntry+entryLen > len(sharedBlock) {
			continue
		}
		sb := sharedBlock[disk.SizeXattrEntry:]
		name := xattrName(xe, sb[:xe.NameLen], longPrefix)
		value := string(sb[xe.NameLen : int(xe.NameLen)+int(xe.ValueLen)])
		xattrs[name] = value
	}

	// Parse inline xattr entries.
	for pos+disk.SizeXattrEntry <= len(buf) {
		var xe disk.XattrEntry
		if _, err := binary.Decode(buf[pos:pos+disk.SizeXattrEntry], binary.LittleEndian, &xe); err != nil {
			break
		}
		pos += disk.SizeXattrEntry

		entryLen := int(xe.NameLen) + int(xe.ValueLen)
		if pos+entryLen > len(buf) {
			break
		}

		name := xattrName(xe, buf[pos:pos+int(xe.NameLen)], longPrefix)
		pos += int(xe.NameLen)
		value := string(buf[pos : pos+int(xe.ValueLen)])
		pos += int(xe.ValueLen)

		xattrs[name] = value

		// Round up to 4-byte boundary.
		if rem := pos % 4; rem != 0 {
			pos += 4 - rem
		}
	}
	if len(xattrs) == 0 {
		return nil
	}
	return xattrs
}

// xattrName builds the full xattr name from an entry and its raw name bytes.
// longPrefix resolves long prefix indexes when the high bit of NameIndex is set.
func xattrName(xe disk.XattrEntry, rawName []byte, longPrefix func(uint8) (string, error)) string {
	var prefix string
	if xe.NameIndex&0x80 != 0 {
		// Long prefix: high bit set, low 7 bits index the prefix table.
		if longPrefix != nil {
			if p, err := longPrefix(xe.NameIndex & 0x7F); err == nil {
				prefix = p
			}
		}
	} else if xe.NameIndex != 0 {
		prefix = xattrIndex(xe.NameIndex).String()
	}
	return prefix + string(rawName)
}
