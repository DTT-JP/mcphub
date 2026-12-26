package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
)

func (s *state) expect(want int, method, uri string, body []byte, headers ...string) []byte {
	code, b := s.call(method, uri, body, headers)
	if code != want {
		log.Fatalf("失敗 (%d): %s", code, b)
	}
	return b
}

// upload は id を渡すと、受け取り済みの分割を飛ばして再開する。
func (s *state) upload(path, id string) {
	f := must(os.Open(path))
	defer f.Close()
	h := sha256.New()
	size := must(io.Copy(h, f))
	sum := hex.EncodeToString(h.Sum(nil))
	var st struct {
		ID       string  `json:"upload_id"`
		PartSize int64   `json:"part_size"`
		Parts    []int64 `json:"parts"`
		SHA      string  `json:"sha256"`
		Complete bool    `json:"complete"`
	}
	if id == "" {
		body := must(json.Marshal(map[string]any{"name": filepath.Base(path), "size": size, "sha256": sum}))
		must(0, json.Unmarshal(s.expect(201, "POST", "/api/v1/uploads", body), &st))
		id = st.ID
		fmt.Fprintln(os.Stderr, "再開する場合の upload_id:", id)
	} else {
		must(0, json.Unmarshal(s.expect(200, "GET", "/api/v1/uploads/"+id, nil), &st))
		if st.SHA != sum {
			log.Fatal("前回と内容が違うファイルです")
		}
	}
	buf := make([]byte, st.PartSize)
	for n, off := int64(1), int64(0); !st.Complete && off < size; n, off = n+1, off+st.PartSize {
		if slices.Contains(st.Parts, n) {
			continue
		}
		b := buf[:min(st.PartSize, size-off)]
		must(f.ReadAt(b, off))
		s.expect(204, "PUT", fmt.Sprintf("/api/v1/uploads/%s/parts/%d", id, n), b)
	}
	body := must(json.Marshal(map[string]string{"sha256": sum}))
	fmt.Printf("%s", s.expect(201, "POST", "/api/v1/uploads/"+id+"/complete", body))
}

const chunk = 8 << 20

// download は out.partial に追記するので、途中で止まっても続きから取れる。
func (s *state) download(id, out string) {
	if _, err := os.Stat(out); err == nil {
		log.Fatalf("%s はもうあります", out)
	}
	var want, name string
	for after := int64(0); want == ""; {
		var list struct {
			Items []struct {
				ID, Name, SHA256 string
				Size             int64
			}
			Next int64 `json:"next_after"`
		}
		must(0, json.Unmarshal(s.expect(200, "GET", fmt.Sprintf("/api/v1/files?after=%d", after), nil), &list))
		if len(list.Items) == 0 {
			log.Fatal("ファイルが見つかりません")
		}
		for _, it := range list.Items {
			if it.ID == id {
				want, name = it.SHA256, it.Name
			}
		}
		after = list.Next
	}
	f := must(os.OpenFile(out+".partial", os.O_CREATE|os.O_RDWR, 0o600))
	defer f.Close()
	off := must(f.Seek(0, io.SeekEnd))
	for {
		code, b := s.call("GET", "/api/v1/files/"+id, nil, []string{"Range", fmt.Sprintf("bytes=%d-%d", off, off+chunk-1)})
		if code == 416 || (code == 200 && len(b) == 0) { // 取り終えた、または0バイト
			break
		}
		if code != 206 {
			log.Fatalf("失敗 (%d): %s", code, b)
		}
		must(f.Write(b))
		off += int64(len(b))
		if len(b) < chunk {
			break
		}
	}
	must(f.Seek(0, io.SeekStart))
	h := sha256.New()
	must(io.Copy(h, f))
	if hex.EncodeToString(h.Sum(nil)) != want {
		log.Fatalf("SHA-256が一致しません。%s.partial を削除してやり直してください", out)
	}
	must(0, os.Rename(out+".partial", out))
	fmt.Printf("保存しました: %s (%s)\n", out, name)
}
