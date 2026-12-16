// Command winres writes a Windows resource object (.syso) with the app's
// icon, version information and manifest. The Go linker picks it up when the
// file sits in the package folder, so Windows shows a named, versioned program
// instead of an anonymous one. build.sh runs it; it needs only the standard
// library.
//
//	go run ./tools/winres -arch amd64 -version 1.0.2 -o rsrc_windows_amd64.syso
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

const (
	rtIcon      = 3
	rtGroupIcon = 14
	rtVersion   = 16
	rtManifest  = 24
	langEnUS    = 0x0409
)

func main() {
	arch := flag.String("arch", "amd64", "amd64 or arm64")
	ver := flag.String("version", "", "version, such as 1.0.2")
	out := flag.String("o", "", "output .syso path")
	file := flag.String("file", "ssdwatchw.exe", "the executable's file name")
	desc := flag.String("desc", "SSD Write Watcher", "file description")
	ico := flag.String("ico", "", "also write the icon as an .ico file, for the installer")
	flag.Parse()
	if *ver == "" || *out == "" {
		log.Fatal("need -version and -o")
	}
	var machine, relocType uint16
	switch *arch {
	case "amd64":
		machine, relocType = 0x8664, 0x0003 // IMAGE_REL_AMD64_ADDR32NB
	case "arm64":
		machine, relocType = 0xAA64, 0x0002 // IMAGE_REL_ARM64_ADDR32NB
	default:
		log.Fatalf("unsupported arch %q", *arch)
	}

	res := map[uint32][]resource{}
	sizes := []int{16, 24, 32, 48, 64, 256}
	var group bytes.Buffer
	binary.Write(&group, binary.LittleEndian, [3]uint16{0, 1, uint16(len(sizes))})
	for i, size := range sizes {
		data := iconPNG(size)
		id := uint16(i + 1)
		res[rtIcon] = append(res[rtIcon], resource{uint32(id), data})
		dim := uint8(size)
		if size >= 256 {
			dim = 0
		}
		group.Write([]byte{dim, dim, 0, 0})
		binary.Write(&group, binary.LittleEndian, struct {
			Planes, BitCount uint16
			Bytes            uint32
			ID               uint16
		}{1, 32, uint32(len(data)), id})
	}
	res[rtGroupIcon] = []resource{{1, group.Bytes()}}
	if *ico != "" {
		if err := os.WriteFile(*ico, icoFile(sizes, res[rtIcon]), 0o644); err != nil {
			log.Fatal(err)
		}
	}
	res[rtVersion] = []resource{{1, versionInfo(*ver, *file, *desc)}}
	res[rtManifest] = []resource{{1, []byte(manifest)}}

	if err := os.WriteFile(*out, coff(machine, relocType, res), 0o644); err != nil {
		log.Fatal(err)
	}
}

// icoFile is the .ico form of the icon: the same directory as the resource's
// group, but each entry gives its image's file offset instead of a resource ID.
func icoFile(sizes []int, images []resource) []byte {
	var b bytes.Buffer
	binary.Write(&b, binary.LittleEndian, [3]uint16{0, 1, uint16(len(images))})
	offset := 6 + 16*len(images)
	for i, img := range images {
		dim := uint8(sizes[i])
		if sizes[i] >= 256 {
			dim = 0
		}
		b.Write([]byte{dim, dim, 0, 0})
		binary.Write(&b, binary.LittleEndian, [2]uint16{1, 32})
		binary.Write(&b, binary.LittleEndian, [2]uint32{uint32(len(img.data)), uint32(offset)})
		offset += len(img.data)
	}
	for _, img := range images {
		b.Write(img.data)
	}
	return b.Bytes()
}

type resource struct {
	id   uint32
	data []byte
}

// coff lays out a .rsrc section (type, then ID, then language directories)
// and wraps it in a COFF object. Each data entry's address is an image-relative
// offset, so it gets a relocation against the section symbol.
func coff(machine, relocType uint16, res map[uint32][]resource) []byte {
	types := make([]uint32, 0, len(res))
	for t := range res {
		types = append(types, t)
		sort.Slice(res[t], func(i, j int) bool { return res[t][i].id < res[t][j].id })
	}
	sort.Slice(types, func(i, j int) bool { return types[i] < types[j] })

	dirSize := func(n int) int { return 16 + 8*n }
	total := len(res[rtIcon]) + len(res[rtGroupIcon]) + len(res[rtVersion]) + len(res[rtManifest])
	nameDirs, langDirs := 0, 0
	for _, t := range types {
		nameDirs += dirSize(len(res[t]))
		langDirs += dirSize(1) * len(res[t])
	}
	rootAt := 0
	nameAt := dirSize(len(types))
	langAt := nameAt + nameDirs
	entryAt := langAt + langDirs
	dataAt := entryAt + 16*total

	sec := make([]byte, dataAt)
	le := binary.LittleEndian
	writeDir := func(at, n int) {
		le.PutUint16(sec[at+14:], uint16(n)) // NumberOfIdEntries
	}
	var relocs []uint32
	writeDir(rootAt, len(types))
	nameCursor, langCursor, entryCursor := nameAt, langAt, entryAt
	for ti, t := range types {
		le.PutUint32(sec[rootAt+16+8*ti:], t)
		le.PutUint32(sec[rootAt+16+8*ti+4:], uint32(nameCursor)|0x80000000)
		writeDir(nameCursor, len(res[t]))
		for ri, r := range res[t] {
			le.PutUint32(sec[nameCursor+16+8*ri:], r.id)
			le.PutUint32(sec[nameCursor+16+8*ri+4:], uint32(langCursor)|0x80000000)
			writeDir(langCursor, 1)
			le.PutUint32(sec[langCursor+16:], langEnUS)
			le.PutUint32(sec[langCursor+20:], uint32(entryCursor))
			langCursor += dirSize(1)

			for len(sec)%8 != 0 {
				sec = append(sec, 0)
			}
			le.PutUint32(sec[entryCursor:], uint32(len(sec))) // section offset; relocated to an RVA
			le.PutUint32(sec[entryCursor+4:], uint32(len(r.data)))
			relocs = append(relocs, uint32(entryCursor))
			entryCursor += 16
			sec = append(sec, r.data...)
		}
		nameCursor += dirSize(len(res[t]))
	}
	for len(sec)%4 != 0 {
		sec = append(sec, 0)
	}

	const fileHeader, sectionHeader = 20, 40
	rawAt := fileHeader + sectionHeader
	relocAt := rawAt + len(sec)
	symAt := relocAt + 10*len(relocs)

	var b bytes.Buffer
	binary.Write(&b, le, struct {
		Machine              uint16
		NumberOfSections     uint16
		TimeDateStamp        uint32
		PointerToSymbolTable uint32
		NumberOfSymbols      uint32
		SizeOfOptionalHeader uint16
		Characteristics      uint16
	}{machine, 1, 0, uint32(symAt), 1, 0, 0})
	binary.Write(&b, le, struct {
		Name                 [8]byte
		VirtualSize          uint32
		VirtualAddress       uint32
		SizeOfRawData        uint32
		PointerToRawData     uint32
		PointerToRelocations uint32
		PointerToLinenumbers uint32
		NumberOfRelocations  uint16
		NumberOfLinenumbers  uint16
		Characteristics      uint32
	}{[8]byte{'.', 'r', 's', 'r', 'c'}, 0, 0, uint32(len(sec)), uint32(rawAt), uint32(relocAt), 0, uint16(len(relocs)), 0,
		0x40000040}) // initialized data, readable
	b.Write(sec)
	for _, r := range relocs {
		binary.Write(&b, le, struct {
			VirtualAddress uint32
			Symbol         uint32
			Type           uint16
		}{r, 0, relocType})
	}
	binary.Write(&b, le, struct {
		Name          [8]byte
		Value         uint32
		SectionNumber int16
		Type          uint16
		StorageClass  uint8
		NumberOfAux   uint8
	}{[8]byte{'.', 'r', 's', 'r', 'c'}, 0, 1, 0, 3, 0}) // IMAGE_SYM_CLASS_STATIC
	binary.Write(&b, le, uint32(4)) // empty string table
	return b.Bytes()
}

// versionInfo builds VS_VERSIONINFO, which Explorer and Task Manager show as
// the file's description, product name and version.
func versionInfo(ver, file, desc string) []byte {
	parts := [4]uint32{}
	for i, p := range strings.SplitN(ver, ".", 4) {
		n, err := strconv.Atoi(p)
		if err != nil {
			log.Fatalf("bad version %q", ver)
		}
		parts[i] = uint32(n)
	}
	ms, ls := parts[0]<<16|parts[1], parts[2]<<16|parts[3]
	var fixed bytes.Buffer
	binary.Write(&fixed, binary.LittleEndian, [13]uint32{
		0xFEEF04BD, 0x00010000, ms, ls, ms, ls,
		0x3F, 0, // flags mask, flags
		0x00040004, // VOS_NT_WINDOWS32
		1,          // VFT_APP
		0, 0, 0,
	})
	four := fmt.Sprintf("%d.%d.%d.%d", parts[0], parts[1], parts[2], parts[3])
	strs := [][2]string{
		{"CompanyName", "SSD Write Watcher"},
		{"FileDescription", desc},
		{"FileVersion", four},
		{"InternalName", strings.TrimSuffix(file, ".exe")},
		{"LegalCopyright", "Licensed under the Apache License 2.0"},
		{"OriginalFilename", file},
		{"ProductName", "SSD Write Watcher"},
		{"ProductVersion", ver},
		{"Comments", "Warns when an app writes too much to the SSD. https://github.com/ankittanwar456/SSDWatch"},
	}
	var table []([]byte)
	for _, s := range strs {
		v := utf16z(s[1])
		table = append(table, verNode(s[0], v, 1, uint16(len(v)/2)))
	}
	stringTable := verNode("040904B0", nil, 1, 0, table...)
	stringFileInfo := verNode("StringFileInfo", nil, 1, 0, stringTable)
	translation := verNode("Translation", []byte{0x09, 0x04, 0xB0, 0x04}, 0, 4)
	varFileInfo := verNode("VarFileInfo", nil, 1, 0, translation)
	return verNode("VS_VERSION_INFO", fixed.Bytes(), 0, uint16(fixed.Len()), stringFileInfo, varFileInfo)
}

// verNode encodes one version-info block: length, value length, type, key,
// value and children, each 32-bit aligned.
func verNode(key string, value []byte, typ, valueLen uint16, children ...[]byte) []byte {
	b := make([]byte, 6)
	binary.LittleEndian.PutUint16(b[2:], valueLen)
	binary.LittleEndian.PutUint16(b[4:], typ)
	b = append(b, utf16z(key)...)
	pad := func() {
		for len(b)%4 != 0 {
			b = append(b, 0)
		}
	}
	pad()
	b = append(b, value...)
	for _, c := range children {
		pad()
		b = append(b, c...)
	}
	binary.LittleEndian.PutUint16(b, uint16(len(b)))
	return b
}

func utf16z(s string) []byte {
	u := utf16.Encode([]rune(s + "\x00"))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2*i:], c)
	}
	return b
}

const manifest = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <assemblyIdentity type="win32" name="SSDWriteWatcher" version="1.0.0.0" processorArchitecture="*"/>
  <description>SSD Write Watcher</description>
  <dependency>
    <dependentAssembly>
      <assemblyIdentity type="win32" name="Microsoft.Windows.Common-Controls" version="6.0.0.0" processorArchitecture="*" publicKeyToken="6595b64144ccf1df" language="*"/>
    </dependentAssembly>
  </dependency>
  <trustInfo xmlns="urn:schemas-microsoft-com:asm.v3">
    <security>
      <requestedPrivileges>
        <requestedExecutionLevel level="asInvoker" uiAccess="false"/>
      </requestedPrivileges>
    </security>
  </trustInfo>
  <compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1">
    <application>
      <supportedOS Id="{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}"/>
      <supportedOS Id="{1f676c76-80e1-4239-95bb-83d0f6d0da78}"/>
      <supportedOS Id="{4a2f28e3-53b9-4441-ba9c-d69d4a4a6e38}"/>
      <supportedOS Id="{35138b9a-5d96-4fbd-8e2d-a2440225f93a}"/>
    </application>
  </compatibility>
  <application xmlns="urn:schemas-microsoft-com:asm.v3">
    <windowsSettings>
      <dpiAware xmlns="http://schemas.microsoft.com/SMI/2005/WindowsSettings">true/pm</dpiAware>
      <dpiAwareness xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">PerMonitorV2</dpiAwareness>
    </windowsSettings>
  </application>
</assembly>
`

// iconPNG draws the app icon: a drive on a navy tile with a red alert badge.
// Shapes are in a 256-unit space, supersampled 4x4 for smooth edges.
func iconPNG(size int) []byte {
	navy := color.RGBA{31, 58, 95, 255}
	white := color.RGBA{241, 245, 249, 255}
	chip := color.RGBA{51, 65, 85, 255}
	gold := color.RGBA{234, 179, 8, 255}
	red := color.RGBA{220, 38, 38, 255}
	type shape struct {
		in func(x, y float64) bool
		c  color.RGBA
	}
	shapes := []shape{
		{func(x, y float64) bool { return roundRect(x, y, 8, 8, 248, 248, 52) }, navy},
		{func(x, y float64) bool {
			return y >= 176 && y <= 196 && x >= 52 && x <= 172 && math.Mod(x-52, 20) < 11
		}, gold},
		{func(x, y float64) bool { return roundRect(x, y, 36, 64, 220, 184, 16) }, white},
		{func(x, y float64) bool {
			return y >= 92 && y <= 156 && ((x >= 56 && x <= 100) || (x >= 112 && x <= 156))
		}, chip},
		{func(x, y float64) bool { return circle(x, y, 190, 190, 56) }, white},
		{func(x, y float64) bool { return circle(x, y, 190, 190, 46) }, red},
		{func(x, y float64) bool {
			return roundRect(x, y, 182, 156, 198, 202, 6) || circle(x, y, 190, 219, 9)
		}, white},
	}
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	const ss = 4
	scale := 256 / float64(size)
	for py := 0; py < size; py++ {
		for px := 0; px < size; px++ {
			var r, g, b, a float64
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					x := (float64(px) + (float64(sx)+0.5)/ss) * scale
					y := (float64(py) + (float64(sy)+0.5)/ss) * scale
					for i := len(shapes) - 1; i >= 0; i-- {
						if shapes[i].in(x, y) {
							c := shapes[i].c
							r, g, b, a = r+float64(c.R), g+float64(c.G), b+float64(c.B), a+255
							break
						}
					}
				}
			}
			if a == 0 {
				continue
			}
			n := float64(ss * ss)
			cov := a / 255
			img.SetNRGBA(px, py, color.NRGBA{uint8(r / cov), uint8(g / cov), uint8(b / cov), uint8(a / n)})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		log.Fatal(err)
	}
	return buf.Bytes()
}

func circle(x, y, cx, cy, r float64) bool {
	return (x-cx)*(x-cx)+(y-cy)*(y-cy) <= r*r
}

func roundRect(x, y, x0, y0, x1, y1, r float64) bool {
	if x < x0 || x > x1 || y < y0 || y > y1 {
		return false
	}
	cx := math.Max(x0+r, math.Min(x, x1-r))
	cy := math.Max(y0+r, math.Min(y, y1-r))
	return circle(x, y, cx, cy, r)
}
