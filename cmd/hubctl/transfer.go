package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"time"
)

// transfer は file-push / file-pull のジョブを作り、終わるまで待つ。
func (s *state) transfer(path string, body map[string]any) {
	raw, _ := json.Marshal(body)
	code, b := s.call("POST", path, raw, nil)
	var out struct {
		JobID      string `json:"job_id"`
		State      string `json:"state"`
		ApprovalID string `json:"approval_id"`
		Code       string `json:"code"`
		Message    string `json:"message"`
	}
	if json.Unmarshal(b, &out) != nil || code != 202 {
		log.Fatalf("失敗 (%d): %s", code, b)
	}
	fmt.Fprintf(os.Stderr, "job_id: %s (state: %s)\n", out.JobID, out.State)
	if out.State == "awaiting_approval" {
		fmt.Fprintf(os.Stderr, "承認待ちです。持ち主が許可すると転送が始まります (approval_id: %s)\n", out.ApprovalID)
	}
	deadline := time.Now().Add(12 * time.Hour)
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		code, b := s.call("GET", "/api/v1/jobs/"+out.JobID, nil, nil)
		var job struct {
			State  string `json:"state"`
			Output []struct {
				Stream string `json:"stream"`
				Data   string `json:"data"`
			} `json:"output"`
		}
		if code == 404 {
			log.Fatalf("ジョブが見つかりません: %s", b)
		}
		if code != 200 || json.Unmarshal(b, &job) != nil {
			continue
		}
		switch job.State {
		case "succeeded":
			for _, o := range job.Output {
				d, _ := base64.StdEncoding.DecodeString(o.Data)
				if o.Stream == "stdout" {
					fmt.Printf("%s\n", d)
				} else {
					fmt.Fprintf(os.Stderr, "%s", d)
				}
			}
			return
		case "failed", "cancelled", "unknown":
			for _, o := range job.Output {
				d, _ := base64.StdEncoding.DecodeString(o.Data)
				fmt.Fprintf(os.Stderr, "%s: %s\n", o.Stream, d)
			}
			log.Fatalf("転送が完了しませんでした (state: %s)", job.State)
		}
	}
	log.Fatal("待ち時間を超えました")
}
