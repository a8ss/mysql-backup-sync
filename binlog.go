package main

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var binlogNamePattern = regexp.MustCompile(`^([A-Za-z0-9_-][A-Za-z0-9_.-]*\.)([0-9]{1,19})$`)

func logName(name string) string {
	if prefix, tail, ok := strings.Cut(name, "_binlog_"); ok && strings.HasPrefix(prefix, "cdb") {
		name = tail
	}
	return name
}

// Some CDB archives are named cdb…_binlog_mysqlbin.N while the server
// records mysql-bin.N. Keep the original artifact name and key for downloads.
func archiveLogName(name, reference string) string {
	raw := logName(name)
	if raw != name && strings.HasPrefix(reference, "mysql-bin.") && strings.HasPrefix(raw, "mysqlbin.") {
		return "mysql-bin." + strings.TrimPrefix(raw, "mysqlbin.")
	}
	return raw
}

// For the alternate spelling, require evidence from the actual Rotate event.
func verifyArchiveRotation(name, source, next string) error {
	if next == "" && logName(name) == source {
		return nil
	}
	family, n, ok := logNumber(source)
	nextFamily, nextN, valid := logNumber(next)
	if !ok || !valid || family != nextFamily || nextN != n+1 || archiveLogName(name, source) != source {
		return fmt.Errorf("无法从轮转事件确认归档 %s 对应 %s", name, source)
	}
	return nil
}

func logNumber(name string) (string, uint64, bool) {
	m := binlogNamePattern.FindStringSubmatch(name)
	if m == nil {
		return "", 0, false
	}
	n, err := strconv.ParseUint(m[2], 10, 64)
	return m[1], n, err == nil && n > 0
}

func contiguousFiles(files []artifact, first string) ([]artifact, error) {
	family, required, ok := logNumber(first)
	if !ok {
		return nil, errors.New("回放位点的 binlog 文件名无效")
	}
	byNumber := make(map[uint64]artifact)
	foreign := false
	for _, f := range files {
		prefix, number, ok := logNumber(archiveLogName(f.Name, first))
		if !ok || prefix != family {
			foreign = true
			continue
		}
		if number < required {
			continue
		}
		if last, ok := byNumber[number]; ok && last.key() != f.key() {
			return nil, fmt.Errorf("同一 binlog 序号有多个归档，无法确认连续性: %s", logName(f.Name))
		}
		byNumber[number] = f
	}
	if len(byNumber) == 0 && foreign {
		return nil, errors.New("出现其他 binlog 命名序列，无法确认日志连续性")
	}
	keys := make([]uint64, 0, len(byNumber))
	for number := range byNumber {
		keys = append(keys, number)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	ordered := make([]artifact, 0, len(keys))
	for _, number := range keys {
		if number != required {
			return nil, fmt.Errorf("日志缺口: 所需归档序号 %d，已发现 %s", required, logName(byNumber[number].Name))
		}
		ordered = append(ordered, byNumber[number])
		required++
	}
	return ordered, nil
}

type gtidRange struct{ first, last uint64 }
type gtidSet map[string][]gtidRange

func (set gtidSet) add(uuid string, first, last uint64) {
	ranges := set[uuid]
	if len(ranges) > 0 && first >= ranges[len(ranges)-1].first && first <= ranges[len(ranges)-1].last+1 {
		ranges[len(ranges)-1].last = max(ranges[len(ranges)-1].last, last)
		return
	}
	set[uuid] = append(ranges, gtidRange{first, last})
}

func (set gtidSet) merge(other gtidSet) {
	for uuid, ranges := range other {
		for _, r := range ranges {
			set.add(uuid, r.first, r.last)
		}
	}
}

func (set gtidSet) String() string {
	var groups []string
	for uuid, ranges := range set {
		var b strings.Builder
		b.WriteString(uuid)
		for _, r := range ranges {
			fmt.Fprintf(&b, ":%d", r.first)
			if r.last != r.first {
				fmt.Fprintf(&b, "-%d", r.last)
			}
		}
		groups = append(groups, b.String())
	}
	sort.Strings(groups)
	return strings.Join(groups, ",")
}

func sid(b []byte) string {
	s := hex.EncodeToString(b)
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}

func previousGTIDs(data []byte) (gtidSet, error) {
	set := make(gtidSet)
	invalid := errors.New("Previous_gtids 事件无效")
	if len(data) < 8 {
		return nil, invalid
	}
	count := binary.LittleEndian.Uint64(data)
	data = data[8:]
	for range count {
		if len(data) < 24 {
			return nil, invalid
		}
		name, intervals := sid(data[:16]), binary.LittleEndian.Uint64(data[16:24])
		data = data[24:]
		for range intervals {
			if len(data) < 16 {
				return nil, invalid
			}
			start, end := binary.LittleEndian.Uint64(data[:8]), binary.LittleEndian.Uint64(data[8:16])
			if start == 0 || end <= start || end > 1<<63 {
				return nil, invalid
			}
			set.add(name, start, end-1)
			data = data[16:]
		}
	}
	if len(data) != 0 {
		return nil, invalid
	}
	return set, nil
}

type binlogMeta struct {
	EventUnix *uint32
	Version   string
	End       uint64
	Next      string
	Prefix    gtidSet
	Units     gtidSet
	Anonymous bool
}

// Track event groups before handing row decoding to mysqlbinlog.
func inspectBinlog(path string, start uint64) (binlogMeta, error) {
	const (
		headerLen  = 19
		query      = 2
		xid        = 16
		rotate     = 4
		format     = 15
		gtid       = 33
		anonymous  = 34
		previous   = 35
		gtidTagged = 42
	)
	meta := binlogMeta{Prefix: make(gtidSet), Units: make(gtidSet)}
	f, err := os.Open(path)
	if err != nil {
		return meta, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return meta, err
	}
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil || string(magic[:]) != "\xfebin" {
		return meta, errors.New("不是可回放的 MySQL 原始 binlog")
	}
	var header [headerLen]byte
	var prefix gtidSet
	var checksum bool
	var tx transactionState
	size := uint64(info.Size())
	if start < 4 || start > size {
		return meta, errors.New("回放位点超出 binlog 文件")
	}
	for at := uint64(4); at < size; {
		if at == start && tx != outside {
			return meta, errors.New("回放位点不在事务边界")
		}
		if _, err := io.ReadFull(f, header[:]); err != nil {
			return meta, errors.New("binlog 事件头不完整")
		}
		event := header[4]
		if (at == 4) != (event == format) || meta.Next != "" {
			return meta, errors.New("binlog 格式或轮转事件位置无效")
		}
		length := uint64(binary.LittleEndian.Uint32(header[9:13]))
		if length < headerLen || length > size-at || at < start && at+length > start {
			return meta, errors.New("binlog 事件不完整或回放位点不在事件边界")
		}
		var payload []byte
		switch event {
		case format, rotate, gtid, previous, query, xid, anonymous, gtidTagged:
			if length > 8<<20 {
				return meta, errors.New("binlog 元数据事件超出大小限制")
			}
			payload = make([]byte, length-headerLen)
			if _, err := io.ReadFull(f, payload); err != nil {
				return meta, errors.New("binlog 元数据不完整")
			}
			if event == format && len(payload) >= 5 && payload[len(payload)-5] == 1 {
				checksum = true
			}
			if checksum {
				if len(payload) < 4 || crc32.Update(crc32.ChecksumIEEE(header[:]), crc32.IEEETable, payload[:len(payload)-4]) != binary.LittleEndian.Uint32(payload[len(payload)-4:]) {
					return meta, errors.New("binlog 元数据校验失败")
				}
				payload = payload[:len(payload)-4]
			}
			switch event {
			case format:
				if len(payload) >= 52 {
					meta.Version = string(versionNumber.Find(payload[2:52]))
				}
			case xid:
				if len(payload) != 8 {
					return meta, errors.New("XID 事件无效")
				}
			case anonymous, gtidTagged:
				if at >= start {
					meta.Anonymous = true
				}
			case previous:
				if prefix, err = previousGTIDs(payload); err != nil {
					return meta, err
				}
				meta.Prefix.merge(prefix)
			case gtid:
				if len(payload) < 25 {
					return meta, errors.New("binlog GTID 事件不完整")
				}
				n := binary.LittleEndian.Uint64(payload[17:25])
				if n == 0 || n >= 1<<63 {
					return meta, errors.New("binlog GTID 序号无效")
				}
				if at < start {
					meta.Prefix.add(sid(payload[1:17]), n, n)
				} else {
					meta.Units.add(sid(payload[1:17]), n, n)
				}
			case rotate:
				if len(payload) <= 8 || !binlogNamePattern.Match(payload[8:]) {
					return meta, errors.New("binlog Rotate 事件无效")
				}
				meta.Next = string(payload[8:])
			}
		default:
			if _, err := f.Seek(int64(length-headerLen), io.SeekCurrent); err != nil {
				return meta, err
			}
		}
		if err := tx.accept(event, payload); err != nil {
			return meta, err
		}
		if at >= start && tx == outside && transactionEnd(event, payload) {
			// The v4 header stores source time in whole seconds. Zero is unknown.
			if meta.EventUnix == nil {
				meta.EventUnix = new(uint32)
			}
			*meta.EventUnix = binary.LittleEndian.Uint32(header[:4])
		}
		at += length
	}
	if tx != outside || size == 4 {
		return meta, errors.New("归档结束时事务未闭合或缺少格式事件")
	}
	meta.End = size
	return meta, nil
}
