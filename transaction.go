package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

type transactionState uint8

const (
	outside transactionState = iota
	prefixed
	inTransaction
)

// MySQL v4 Query events have a 13-byte post-header, status variables,
// a NUL-terminated database name, then the statement. Never log the SQL.
func queryText(payload []byte) (string, error) {
	invalid := errors.New("binlog Query 事件无效")
	if len(payload) < 14 {
		return "", invalid
	}
	pos := 13 + int(binary.LittleEndian.Uint16(payload[11:13])) + int(payload[8])
	if pos+1 >= len(payload) || payload[pos] != 0 {
		return "", invalid
	}
	stmt := strings.TrimSpace(string(payload[pos+1:]))
	if stmt == "" {
		return "", invalid
	}
	return strings.TrimSuffix(stmt, ";"), nil
}

// Call only after a validated event returned the parser to outside.
func transactionEnd(kind byte, data []byte) bool {
	if kind == 16 {
		return true
	}
	if kind != 2 {
		return false
	}
	query, err := queryText(data)
	if err != nil {
		return false
	}
	if strings.EqualFold(query, "COMMIT") {
		return true
	}
	end := strings.IndexFunc(query, unicode.IsSpace)
	if end < 1 {
		return false
	}
	switch strings.ToUpper(query[:end]) {
	case "CREATE", "ALTER", "DROP", "RENAME", "TRUNCATE":
		return true
	}
	return false
}

func (tx *transactionState) accept(kind byte, data []byte) error {
	invalid := errors.New("无法核实 binlog 事务边界")
	switch kind {
	case 3, 4, 15, 35: // Stop, Rotate, Format_description, Previous_gtids
		if *tx != outside {
			return invalid
		}
	case 33, 34, 42: // GTID, Anonymous_gtid, tagged GTID
		if *tx != outside {
			return invalid
		}
		*tx = prefixed
	case 5, 13, 14: // Intvar, Rand, User_var belong to the following statement.
		if *tx == outside {
			*tx = prefixed
		}
	case 2:
		q, err := queryText(data)
		if err != nil {
			return err
		}
		switch {
		case strings.EqualFold(q, "BEGIN"), strings.EqualFold(q, "START TRANSACTION"):
			if *tx == inTransaction {
				return invalid
			}
			*tx = inTransaction
		case strings.EqualFold(q, "COMMIT"), strings.EqualFold(q, "ROLLBACK"):
			if *tx != inTransaction {
				return invalid
			}
			*tx = outside
		case len(q) > 2 && strings.EqualFold(q[:2], "XA"):
			return errors.New("暂不支持 XA 事务边界")
		default:
			if *tx != inTransaction {
				*tx = outside
			}
		}
	case 16: // XID
		if *tx != inTransaction {
			return invalid
		}
		*tx = outside
	case 19, 23, 24, 25, 29, 30, 31, 32, 39: // Table_map, Rows_query, Rows
		if *tx != inTransaction {
			return invalid
		}
	default:
		return fmt.Errorf("不支持事件类型 %d，无法确认事务边界", kind)
	}
	return nil
}
