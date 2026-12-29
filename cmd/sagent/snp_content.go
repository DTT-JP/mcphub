package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

const snpChunkSize = 4 << 20

// putContent uploads data to /node/v0/jobs/{id}/content in Node-Range chunks.
func (s *snpSession) putContent(ctx context.Context, jobID string, data []byte, mime string) error {
	total := len(data)
	if total == 0 {
		res, err := s.c.do(ctx, "PUT", "/node/v0/jobs/"+jobID+"/content", nil, map[string]string{
			"Content-Type": mime, "Node-Range": "bytes */0",
		}, snpDoOpts{})
		if err != nil {
			return err
		}
		if res.Status != 204 {
			return snpErrOf(res)
		}
		return nil
	}
	for start := 0; start < total; start += snpChunkSize {
		end := start + snpChunkSize - 1
		if end >= total {
			end = total - 1
		}
		chunk := data[start : end+1]
		rangeHdr := "bytes " + strconv.Itoa(start) + "-" + strconv.Itoa(end) + "/" + strconv.Itoa(total)
		res, err := s.c.do(ctx, "PUT", "/node/v0/jobs/"+jobID+"/content", chunk, map[string]string{
			"Content-Type": mime, "Node-Range": rangeHdr,
		}, snpDoOpts{})
		if err != nil {
			return err
		}
		if end+1 >= total {
			if res.Status != 204 {
				return snpErrOf(res)
			}
		} else if res.Status != 202 && res.Status != 204 {
			return snpErrOf(res)
		}
	}
	return nil
}

// getContentFull downloads the whole content of jobID via GET /content.
func (s *snpSession) getContentFull(ctx context.Context, jobID string, size int64) ([]byte, error) {
	if size <= 0 {
		// Unknown or zero size: do an un-ranged GET (server rejects > chunk_max).
		res, err := s.c.do(ctx, "GET", "/node/v0/jobs/"+jobID+"/content", nil, nil, snpDoOpts{})
		if err != nil {
			return nil, err
		}
		if res.Status != 200 {
			return nil, snpErrOf(res)
		}
		return res.Body, nil
	}
	out := make([]byte, 0, size)
	for start := int64(0); start < size; start += snpChunkSize {
		end := start + snpChunkSize - 1
		if end >= size {
			end = size - 1
		}
		rangeHdr := "bytes " + strconv.FormatInt(start, 10) + "-" + strconv.FormatInt(end, 10) + "/" + strconv.FormatInt(size, 10)
		res, err := s.c.do(ctx, "GET", "/node/v0/jobs/"+jobID+"/content", nil, map[string]string{"Node-Range": rangeHdr}, snpDoOpts{})
		if err != nil {
			return nil, err
		}
		if res.Status != 206 && res.Status != 200 {
			return nil, snpErrOf(res)
		}
		if strings.TrimSpace(res.Header.Get("Node-Range")) == "" && res.Header.Get("Content-Type") == "application/json" {
			return nil, fmt.Errorf("unexpected JSON content response")
		}
		out = append(out, res.Body...)
	}
	return out, nil
}
