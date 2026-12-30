package main

import (
	"fmt"
	"strings"
)

// named は ID と名前の組 (名前か ID で1件に絞るため)。
type named struct {
	ID, Name string
}

// matchNamed は ID (完全一致) か名前 (大文字小文字を無視した完全一致) で1件に絞る。
// 名前が複数に一致したら、候補の ID を並べて ID で指定するよう伝える。
func matchNamed(query string, entries []named) (int, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return -1, fmt.Errorf("ID か名前を指定してください")
	}
	for i, e := range entries {
		if e.ID == q {
			return i, nil
		}
	}
	var hits []int
	for i, e := range entries {
		if strings.EqualFold(e.Name, q) {
			hits = append(hits, i)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return -1, fmt.Errorf("「%s」に一致するものが見つかりません", q)
	default:
		lines := make([]string, len(hits))
		for i, h := range hits {
			lines[i] = fmt.Sprintf("  %s  (%s)", entries[h].Name, entries[h].ID)
		}
		return -1, fmt.Errorf("「%s」に一致する名前が複数あります。ID で指定してください:\n%s", q, strings.Join(lines, "\n"))
	}
}

func principalsNamed(items []Principal) []named {
	out := make([]named, len(items))
	for i, p := range items {
		out[i] = named{p.ID, p.Name}
	}
	return out
}

func resolvePrincipal(items []Principal, query string) (Principal, error) {
	i, err := matchNamed(query, principalsNamed(items))
	if err != nil {
		return Principal{}, err
	}
	return items[i], nil
}

func filterKind(items []Principal, kinds ...string) []Principal {
	out := []Principal{}
	for _, p := range items {
		for _, k := range kinds {
			if p.Kind == k {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

// resolveKind は指定の種類 (device / ai) の主体に絞って解決する。
func resolveKind(items []Principal, query string, kind string) (Principal, error) {
	subset := filterKind(items, kind)
	p, err := resolvePrincipal(subset, query)
	if err != nil {
		if other, e2 := resolvePrincipal(items, query); e2 == nil {
			return Principal{}, fmt.Errorf("「%s」は %s です（%s ではありません）", query, kindLabel(other.Kind), kindLabel(kind))
		}
		switch kind {
		case "device":
			return Principal{}, fmt.Errorf("%v\nPC の一覧は `shubctl devices` で確認できます", err)
		case "ai":
			return Principal{}, fmt.Errorf("%v\nAI の一覧は `shubctl ai` で確認できます", err)
		}
		return Principal{}, err
	}
	return p, nil
}

func resolveDevice(items []Principal, query string) (Principal, error) {
	return resolveKind(items, query, "device")
}

func resolveAI(items []Principal, query string) (Principal, error) {
	return resolveKind(items, query, "ai")
}

func resolveClient(items []ClientInfo, query string) (ClientInfo, error) {
	ns := make([]named, len(items))
	for i, c := range items {
		ns[i] = named{c.ID, c.Name}
	}
	i, err := matchNamed(query, ns)
	if err != nil {
		return ClientInfo{}, fmt.Errorf("%v\nクライアントの一覧は `shubctl clients` で確認できます", err)
	}
	return items[i], nil
}

// resolveApproval は承認待ちを ID (完全一致か、重複しない先頭一致) で探す。
func resolveApproval(items []Approval, query string) (Approval, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return Approval{}, fmt.Errorf("承認IDを指定してください")
	}
	for _, a := range items {
		if a.ID == q {
			return a, nil
		}
	}
	var hits []Approval
	for _, a := range items {
		if strings.HasPrefix(a.ID, q) {
			hits = append(hits, a)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return Approval{}, fmt.Errorf("承認待ち「%s」が見つかりません（`shubctl approvals` で一覧を確認してください）", q)
	default:
		return Approval{}, fmt.Errorf("「%s」に一致する承認待ちが複数あります。ID を長く指定してください", q)
	}
}

// resolveStop は緊急停止を ID (完全一致か、重複しない先頭一致) で探す。
func resolveStop(items []Stop, query string) (Stop, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return Stop{}, fmt.Errorf("停止IDを指定してください")
	}
	for _, s := range items {
		if s.ID == q {
			return s, nil
		}
	}
	var hits []Stop
	for _, s := range items {
		if strings.HasPrefix(s.ID, q) {
			hits = append(hits, s)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return Stop{}, fmt.Errorf("緊急停止「%s」が見つかりません（`shubctl stops` で一覧を確認してください）", q)
	default:
		return Stop{}, fmt.Errorf("「%s」に一致する緊急停止が複数あります。ID を長く指定してください", q)
	}
}
