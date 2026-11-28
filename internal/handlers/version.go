package handlers

import (
	"strconv"
	"strings"
)

// compareVersions 按 x.y.z 逐段比较版本号（缺失段按 0 处理）。
// 返回 -1 / 0 / 1。忽略常见的 v 前缀；非数字段按字符串比较，避免 2.1.100 < 2.1.55。
func compareVersions(a, b string) int {
	pa := splitVersion(a)
	pb := splitVersion(b)
	n := len(pa)
	if len(pb) > n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		// 缺失段按 0 处理（2.1 与 2.1.0 相等），避免空串走字符串比较误判版本更新。
		sa, sb := "0", "0"
		if i < len(pa) && pa[i] != "" {
			sa = pa[i]
		}
		if i < len(pb) && pb[i] != "" {
			sb = pb[i]
		}
		na, errA := strconv.Atoi(sa)
		nb, errB := strconv.Atoi(sb)
		if errA == nil && errB == nil {
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
			continue
		}
		if sa != sb {
			if sa < sb {
				return -1
			}
			return 1
		}
	}
	return 0
}

func splitVersion(v string) []string {
	v = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(v), "v"))
	if v == "" {
		return nil
	}
	// 仅保留主版本段，预发布后缀（-beta.1）作为额外段参与比较。
	v = strings.ReplaceAll(v, "-", ".")
	v = strings.ReplaceAll(v, "+", ".")
	return strings.Split(v, ".")
}
