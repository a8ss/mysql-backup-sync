package main

import (
	"errors"
	"sort"
	"strconv"
	"strings"
)

// Normalize interval order, case and overlaps before comparing backup metadata.
func normalizedGTIDs(raw string) (string, bool) {
	ranges := make(gtidSet)
	for _, group := range strings.Split(strings.ToLower(raw), ",") {
		fields := strings.Split(strings.TrimSpace(group), ":")
		if len(fields) < 2 || !uuidPattern.MatchString(fields[0]) {
			return "", false
		}
		for _, part := range fields[1:] {
			a, b, pair := strings.Cut(part, "-")
			start, err := strconv.ParseUint(a, 10, 63)
			if err != nil || start == 0 {
				return "", false
			}
			end := start
			if pair {
				end, err = strconv.ParseUint(b, 10, 63)
				if err != nil || end < start {
					return "", false
				}
			}
			ranges[fields[0]] = append(ranges[fields[0]], gtidRange{start, end})
		}
	}
	result := make(gtidSet)
	for id, rs := range ranges {
		sort.Slice(rs, func(i, j int) bool { return rs[i].first < rs[j].first })
		for _, r := range rs {
			result.add(id, r.first, r.last)
		}
	}
	return result.String(), true
}

func sameGTIDs(a, b string) bool {
	lhs, ok1 := normalizedGTIDs(a)
	rhs, ok2 := normalizedGTIDs(b)
	return ok1 && ok2 && lhs == rhs
}

func checkCloudGTIDs(cloud, backup string) error {
	if cloud != "" && backup != "" && !sameGTIDs(cloud, backup) {
		return errors.New("云端与备份文件的 GTID 集不一致或格式不受支持")
	}
	return nil
}
