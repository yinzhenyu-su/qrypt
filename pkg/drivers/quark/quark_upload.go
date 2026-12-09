package quark

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/drive"
	"github.com/yinzhenyu/qrypt/pkg/drive/session"
	"github.com/yinzhenyu/qrypt/pkg/drivers/internal/driverutil"
	"github.com/yinzhenyu/qrypt/pkg/logging"
	"github.com/yinzhenyu/qrypt/pkg/util"
)

func (d *Driver) PutSource(ctx context.Context, req drive.UploadRequest) (drive.Entry, error) {
	parentID, name, source := req.ParentID, req.Name, req.Source
	size := source.Size()
	parentID = d.resolve(parentID)
	putStart := time.Now()
	mtime := req.ModTime
	if mtime.IsZero() {
		mtime = time.Now()
	}
	logging.L.InfofEvery("quark.upload_start", time.Second, "[QUARK] upload start parent=%q name=%q size=%d", parentID, name, size)

	drive.ReportUploadPhase(req.Progress, drive.UploadPhaseHashing)
	hashData, hasSourceHashes, err := quarkSourceHashes(source)
	if err != nil {
		return drive.Entry{}, err
	}
	sessionKey := ""
	var token quarkToken
	resumedSession := false
	if hasSourceHashes {
		md5Hex, _ := hashData["md5"].(string)
		sha1Hex, _ := hashData["sha1"].(string)
		// 内容指纹（md5+sha1，provider 必填）参与寻址：内容变化 ⇒ Key 变化 ⇒ 旧分片绝不复用。
		sessionKey = session.Identity{ParentID: parentID, Name: name, Size: size, Fingerprint: strings.ToLower(md5Hex) + strings.ToLower(sha1Hex)}.Key()
		if d.sessions != nil {
			if binding, ok := d.sessions.Get(sessionKey); ok {
				if err := json.Unmarshal(binding.Token, &token); err == nil && token.UploadID != "" && token.TaskID != "" {
					resumedSession = true
				} else {
					// 无效绑定：作废重来。
					d.sessions.Delete(sessionKey)
				}
			}
		}
	}

	var preResp upPreResp
	if resumedSession {
		preResp = token.preResp()
		logging.L.InfofEvery("quark.upload_resume", time.Second, "[QUARK] upload resume name=%q task=%q upload_id=%q", name, token.TaskID, token.UploadID)
	} else {
		// 预留绑定：pre 是 provider 上传资源创建，先落盘再调用，
		// 崩溃只留下空句柄绑定（下次作废重来）。
		if sessionKey != "" && d.sessions != nil {
			if raw, err := json.Marshal(quarkToken{}); err != nil {
				return drive.Entry{}, fmt.Errorf("quark: encode upload session: %w", err)
			} else if err := d.sessions.Create(sessionKey, raw); err != nil {
				return drive.Entry{}, fmt.Errorf("quark: persist upload session: %w", err)
			}
		}
		preData := map[string]any{
			"ccp_hash_update": true,
			"file_name":       name,
			"l_created_at":    mtime.UnixMilli(),
			"l_updated_at":    mtime.UnixMilli(),
			"pdir_fid":        parentID,
			"size":            size,
			"format_type":     0,
		}
		if err := d.cl.request(ctx, http.MethodPost, "/file/upload/pre", nil, preData, &preResp); err != nil {
			if sessionKey != "" && d.sessions != nil {
				d.sessions.Delete(sessionKey)
			}
			logging.L.Warnf("[QUARK] upload pre failed parent=%q name=%q size=%d err=%v", parentID, name, size, err)
			return drive.Entry{}, fmt.Errorf("quark: upload pre: %w", err)
		}
		if err := apiError(preResp.respEnvelope); err != nil {
			if sessionKey != "" && d.sessions != nil {
				d.sessions.Delete(sessionKey)
			}
			logging.L.Warnf("[QUARK] upload pre api error parent=%q name=%q size=%d err=%v", parentID, name, size, err)
			return drive.Entry{}, err
		}
	}
	logging.L.InfofEvery("quark.upload_pre_ok", time.Second, "[QUARK] upload pre ok name=%q task=%q upload_id=%q part_size=%d finish=%t", name, preResp.Data.TaskID, preResp.Data.UploadID, preResp.Metadata.PartSize, preResp.Data.Finish)
	d.setUploadDebug(preResp.Data.TaskID, quarkUploadDebug{
		Name:       name,
		ParentID:   parentID,
		TaskID:     preResp.Data.TaskID,
		UploadID:   preResp.Data.UploadID,
		ObjKey:     preResp.Data.ObjKey,
		PartSize:   int64(preResp.Metadata.PartSize),
		BytesTotal: size,
		Stage:      "pre_ok",
		StartedAt:  putStart,
		UpdatedAt:  time.Now(),
	})
	defer d.finishUploadDebug(preResp.Data.TaskID)
	if preResp.Data.Finish && preResp.Data.Fid != "" {
		drive.ReportUploadPhase(req.Progress, drive.UploadPhaseInstant)
		d.updateUploadDebug(preResp.Data.TaskID, func(item *quarkUploadDebug) {
			item.Stage = "instant_finish"
			item.BytesRead = size
		})
		finalFid, err := d.uploadFinish(ctx, preResp.Data.Fid, preResp.Data.ObjKey, preResp.Data.TaskID)
		if err != nil {
			d.setUploadDebugError(preResp.Data.TaskID, err)
			logging.L.Warnf("[QUARK] instant upload finish failed name=%q task=%q fid=%q err=%v", name, preResp.Data.TaskID, preResp.Data.Fid, err)
			return drive.Entry{}, fmt.Errorf("quark: upload finish: %w", err)
		}
		logging.L.InfofEvery("quark.instant_upload_complete", time.Second, "[QUARK] instant upload complete name=%q fid=%q size=%d dur=%s", name, finalFid, size, time.Since(putStart))
		d.debugMu.Lock()
		d.instantUploadCount++
		d.debugMu.Unlock()
		if sessionKey != "" && d.sessions != nil {
			d.sessions.Delete(sessionKey)
		}
		return d.uploadedEntry(ctx, parentID, name, finalFid, size, mtime), nil
	}

	partSize := preResp.Metadata.PartSize
	if partSize <= 0 {
		partSize = 4 * 1024 * 1024
	}

	if !hasSourceHashes {
		// The scan is not optional: a source that never declares hashes cannot
		// be committed. Verified against the live API - skipping
		// /file/update/hash makes /file/upload/finish fail with
		// "code 43001 request cpp error[complete file failed!]". So even when
		// the hashes cannot match anything the provider stores (a source that
		// re-randomizes its bytes per upload, for example) the scan and the
		// update/hash round trip must happen.
		drive.ReportUploadPhase(req.Progress, drive.UploadPhaseHashing)
		hashData, err = quarkComputeSourceHashes(ctx, source, size)
		if err != nil {
			return drive.Entry{}, err
		}
		hasSourceHashes = true
	}
	if hasSourceHashes && !resumedSession {
		finished, finalFid, err := d.updateUploadHash(ctx, preResp.Data.TaskID, preResp.Data.Fid, preResp.Data.ObjKey, hashData, name, size, putStart)
		if err != nil {
			return drive.Entry{}, err
		}
		if finished {
			drive.ReportUploadPhase(req.Progress, drive.UploadPhaseInstant)
			if sessionKey != "" && d.sessions != nil {
				d.sessions.Delete(sessionKey)
			}
			return d.uploadedEntry(ctx, parentID, name, finalFid, size, mtime), nil
		}
	}
	if sessionKey != "" && d.sessions != nil && !resumedSession {
		// 预留已在 pre 前完成：更新为完整句柄；失败则下次作废重来。
		token = quarkToken{
			TaskID:    preResp.Data.TaskID,
			UploadID:  preResp.Data.UploadID,
			ObjKey:    preResp.Data.ObjKey,
			UploadURL: preResp.Data.UploadURL,
			Fid:       preResp.Data.Fid,
			Bucket:    preResp.Data.Bucket,
			Callback:  append(json.RawMessage(nil), preResp.Data.Callback...),
			AuthInfo:  preResp.Data.AuthInfo,
			PartSize:  partSize,
		}
		if raw, err := json.Marshal(token); err != nil {
			return drive.Entry{}, fmt.Errorf("quark: encode upload session: %w", err)
		} else if err := d.sessions.Create(sessionKey, raw); err != nil {
			return drive.Entry{}, fmt.Errorf("quark: persist upload session: %w", err)
		}
	}

	sourceFile, err := source.Open(ctx)
	if err != nil {
		return drive.Entry{}, fmt.Errorf("quark: upload source open: %w", err)
	}
	defer sourceFile.Close()
	drive.ReportUploadPhase(req.Progress, drive.UploadPhaseUploading)

	etagsByPart := map[int]string{}
	if resumedSession {
		for part, etag := range token.Etags {
			etagsByPart[part] = etag
		}
	}
	var totalRead int64
	var submittedParts int
	var completedParts int
	savePart := func(partNumber int, etag string) error {
		etagsByPart[partNumber] = etag
		if sessionKey != "" && d.sessions != nil {
			// 确认记录在 Index 锁内原地更新。分片完成后立即落盘，
			// 这样进程被杀时不会丢失已经成功上传的分片进度。
			// 闭包模式对并发的分片确认也安全。
			d.sessions.TouchWith(sessionKey, func(s *session.Session) {
				var tok quarkToken
				if err := json.Unmarshal(s.Token, &tok); err != nil || tok.UploadID == "" {
					return
				}
				if tok.Etags == nil {
					tok.Etags = map[int]string{}
				}
				tok.Etags[partNumber] = etag
				if raw, err := json.Marshal(tok); err == nil {
					s.Token = raw
				}
			})
			return d.sessions.Flush()
		}
		return nil
	}
	totalParts := int((size + int64(partSize) - 1) / int64(partSize))
	for partNumber := 1; partNumber <= totalParts; partNumber++ {
		offset := int64(partNumber-1) * int64(partSize)
		length := int64(partSize)
		if remaining := size - offset; remaining < length {
			length = remaining
		}
		if length < 0 {
			length = 0
		}
		if _, ok := etagsByPart[partNumber]; ok {
			drive.ReportUploadProgress(req.Progress, length)
		} else {
			logging.L.Debugf("[QUARK] upload part start name=%q task=%q part=%d bytes=%d", name, preResp.Data.TaskID, partNumber, length)
			partReader := func() (io.Reader, error) {
				return io.NewSectionReader(sourceFile, offset, length), nil
			}
			etag, err := d.uploadPart(ctx, &preResp, partNumber, length, partReader)
			if err != nil {
				d.setUploadDebugError(preResp.Data.TaskID, err)
				logging.L.Warnf("[QUARK] upload part failed name=%q task=%q part=%d bytes=%d err=%v", name, preResp.Data.TaskID, partNumber, length, err)
				if sessionKey != "" && d.sessions != nil && (drive.IsNonRetryable(err) || invalidResumedUploadSession(err)) {
					d.sessions.Delete(sessionKey)
				}
				return drive.Entry{}, fmt.Errorf("quark: upload part %d: %w", partNumber, err)
			}
			drive.ReportUploadProgress(req.Progress, length)
			submittedParts++
			completedParts++
			if err := savePart(partNumber, etag); err != nil {
				return drive.Entry{}, fmt.Errorf("quark: persist upload part %d: %w", partNumber, err)
			}
			logging.L.Debugf("[QUARK] upload part complete name=%q task=%q part=%d etag=%q", name, preResp.Data.TaskID, partNumber, etag)
		}
		totalRead += length
		d.updateUploadDebug(preResp.Data.TaskID, func(item *quarkUploadDebug) {
			item.Stage = "uploading_parts"
			item.BytesRead = totalRead
			item.PartsSubmitted = submittedParts
			item.PartsCompleted = completedParts
		})
	}

	etags := make([]string, 0, totalParts)
	for i := 1; i <= totalParts; i++ {
		etags = append(etags, etagsByPart[i])
	}
	if totalRead == 0 {
		logging.L.Debugf("[QUARK] upload empty part start name=%q task=%q", name, preResp.Data.TaskID)
		etag, err := d.uploadPart(ctx, &preResp, 1, 0, func() (io.Reader, error) {
			return strings.NewReader(""), nil
		})
		if err != nil {
			d.setUploadDebugError(preResp.Data.TaskID, err)
			logging.L.Warnf("[QUARK] upload empty part failed name=%q task=%q err=%v", name, preResp.Data.TaskID, err)
			if sessionKey != "" && d.sessions != nil && (drive.IsNonRetryable(err) || invalidResumedUploadSession(err)) {
				d.sessions.Delete(sessionKey)
			}
			return drive.Entry{}, fmt.Errorf("quark: upload part 1: %w", err)
		}
		etags = append(etags, etag)
		if err := savePart(1, etag); err != nil {
			return drive.Entry{}, fmt.Errorf("quark: persist upload part 1: %w", err)
		}
	}
	d.updateUploadDebug(preResp.Data.TaskID, func(item *quarkUploadDebug) { item.Stage = "oss_complete" })
	drive.ReportUploadPhase(req.Progress, drive.UploadPhaseCommitting)
	if err := d.ossComplete(ctx, &preResp, etags); err != nil {
		d.setUploadDebugError(preResp.Data.TaskID, err)
		logging.L.Warnf("[QUARK] upload complete multipart failed name=%q task=%q parts=%d err=%v", name, preResp.Data.TaskID, len(etags), err)
		if sessionKey != "" && d.sessions != nil && (drive.IsNonRetryable(err) || invalidResumedUploadSession(err)) {
			d.sessions.Delete(sessionKey)
		}
		return drive.Entry{}, fmt.Errorf("quark: upload complete: %w", err)
	}
	d.updateUploadDebug(preResp.Data.TaskID, func(item *quarkUploadDebug) { item.Stage = "finish" })
	finalFid, err := d.uploadFinish(ctx, preResp.Data.Fid, preResp.Data.ObjKey, preResp.Data.TaskID)
	if err != nil {
		d.setUploadDebugError(preResp.Data.TaskID, err)
		logging.L.Warnf("[QUARK] upload finish failed name=%q task=%q fid=%q err=%v", name, preResp.Data.TaskID, preResp.Data.Fid, err)
		return drive.Entry{}, fmt.Errorf("quark: upload finish: %w", err)
	}
	logging.L.InfofEvery("quark.upload_complete", time.Second, "[QUARK] upload complete name=%q fid=%q size=%d parts=%d dur=%s", name, finalFid, totalRead, len(etags), time.Since(putStart))
	// provider commit 成功即成功：绑定清理尽力而为，残留由过期回收兜底。
	if sessionKey != "" && d.sessions != nil {
		d.sessions.Delete(sessionKey)
	}
	return d.uploadedEntry(ctx, parentID, name, finalFid, totalRead, mtime), nil
}

// uploadedEntry builds the entry returned after a provider commit. The provider
// may have stored the object under a different name than requested (Quark
// appends a conflict suffix such as " (1)" when the target name appears after
// pre-flight listing), so the driver must report the name the backend actually
// uses; the view/crypt layers rely on it to keep their name mapping truthful.
func (d *Driver) uploadedEntry(ctx context.Context, parentID, requestedName, fid string, size int64, mtime time.Time) drive.Entry {
	storedName := d.resolveStoredName(ctx, parentID, fid, requestedName)
	if storedName != requestedName {
		logging.L.InfofEvery("quark.upload_renamed", time.Second, "[QUARK] provider stored the upload under a renamed object parent=%q requested=%q stored=%q fid=%q", parentID, requestedName, storedName, fid)
	}
	return drive.Entry{ID: fid, ParentID: parentID, Name: storedName, Size: size, ModTime: mtime, CreatedAt: mtime, UpdatedAt: mtime}
}

// resolveStoredName looks an object up by id and returns its stored name.
// Providers do not echo the stored name on upload/rename responses, so the
// driver re-lists the parent; eventual consistency or provider lag can delay
// visibility, hence the bounded retries. fallback is used when the name cannot
// be resolved, preserving the pre-existing behavior (assume the requested name).
func (d *Driver) resolveStoredName(ctx context.Context, parentID, fid, fallback string) string {
	if fid == "" {
		return fallback
	}
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return fallback
			case <-time.After(time.Duration(attempt) * 100 * time.Millisecond):
			}
		}
		entries, err := d.List(ctx, parentID)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.ID == fid {
				return entry.Name
			}
		}
	}
	return fallback
}

func quarkSourceHashes(source drive.ReadOnlyFileSource) (map[string]any, bool, error) {
	md5Sum, ok := drive.SourceHash(source, drive.HashMD5)
	if !ok {
		return nil, false, nil
	}
	sha1Sum, ok := drive.SourceHash(source, drive.HashSHA1)
	if !ok {
		return nil, false, nil
	}
	if len(md5Sum) != md5.Size {
		return nil, false, drive.NonRetryable(fmt.Errorf("quark: source MD5 metadata has %d bytes, want %d", len(md5Sum), md5.Size))
	}
	if len(sha1Sum) != sha1.Size {
		return nil, false, drive.NonRetryable(fmt.Errorf("quark: source SHA-1 metadata has %d bytes, want %d", len(sha1Sum), sha1.Size))
	}
	return map[string]any{
		// Quark stores hashes in lowercase. An uppercase SHA-1 is rejected
		// with "sha1 非法" when the provider already knows the content, which
		// breaks deduplicated uploads.
		"md5":  fmt.Sprintf("%x", md5Sum),
		"sha1": fmt.Sprintf("%x", sha1Sum),
	}, true, nil
}

func quarkComputeSourceHashes(ctx context.Context, source drive.ReadOnlyFileSource, size int64) (map[string]any, error) {
	f, err := source.Open(ctx)
	if err != nil {
		return nil, fmt.Errorf("quark: upload hash open: %w", err)
	}
	defer f.Close()
	md5Hash := md5.New()
	sha1Hash := sha1.New()
	n, err := io.Copy(io.MultiWriter(md5Hash, sha1Hash), f)
	if err != nil {
		return nil, fmt.Errorf("quark: upload hash: %w", err)
	}
	if n != size {
		return nil, fmt.Errorf("quark: upload hash size mismatch: hashed %d, expected %d", n, size)
	}
	return map[string]any{
		"md5":  fmt.Sprintf("%x", md5Hash.Sum(nil)),
		"sha1": fmt.Sprintf("%x", sha1Hash.Sum(nil)),
	}, nil
}

func (d *Driver) updateUploadHash(ctx context.Context, taskID, fid, objKey string, hashData map[string]any, name string, size int64, startedAt time.Time) (bool, string, error) {
	hashData["task_id"] = taskID
	var hashResp hashResp
	d.updateUploadDebug(taskID, func(item *quarkUploadDebug) { item.Stage = "hash_update" })
	if err := d.cl.request(ctx, http.MethodPost, "/file/update/hash", nil, hashData, &hashResp); err != nil {
		d.setUploadDebugError(taskID, err)
		logging.L.Warnf("[QUARK] upload hash update failed name=%q task=%q size=%d err=%v", name, taskID, size, err)
		return false, "", fmt.Errorf("quark: upload hash: %w", err)
	}
	logging.L.InfofEvery("quark.upload_hash_ok", time.Second, "[QUARK] upload hash update ok name=%q task=%q size=%d finish=%t", name, taskID, size, hashResp.Data.Finish)
	if !hashResp.Data.Finish {
		return false, "", nil
	}
	if hashResp.Data.Fid != "" {
		fid = hashResp.Data.Fid
	}
	finalFid, err := d.uploadFinish(ctx, fid, objKey, taskID)
	if err != nil {
		d.setUploadDebugError(taskID, err)
		logging.L.Warnf("[QUARK] hash-finished upload finish failed name=%q task=%q fid=%q err=%v", name, taskID, fid, err)
		return false, "", fmt.Errorf("quark: upload finish: %w", err)
	}
	logging.L.InfofEvery("quark.hash_finished_upload_complete", time.Second, "[QUARK] hash-finished upload complete name=%q fid=%q size=%d dur=%s", name, finalFid, size, time.Since(startedAt))
	d.debugMu.Lock()
	d.instantUploadCount++
	d.debugMu.Unlock()
	return true, finalFid, nil
}

func (d *Driver) uploadFinish(ctx context.Context, fid, objKey, taskID string) (string, error) {
	var resp struct {
		respEnvelope
		Data struct {
			Fid string `json:"fid"`
		} `json:"data"`
	}
	if err := d.cl.request(ctx, http.MethodPost, "/file/upload/finish", nil, map[string]any{
		"obj_key": objKey,
		"task_id": taskID,
	}, &resp); err != nil {
		return fid, err
	}
	if err := apiError(resp.respEnvelope); err != nil {
		return fid, err
	}
	if resp.Data.Fid != "" {
		return resp.Data.Fid, nil
	}
	return fid, nil
}

func (d *Driver) ossComplete(ctx context.Context, pre *upPreResp, etags []string) error {
	if len(etags) == 0 {
		return nil
	}
	var xmlBody strings.Builder
	xmlBody.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<CompleteMultipartUpload>`)
	for i, etag := range etags {
		fmt.Fprintf(&xmlBody, `
<Part>
<PartNumber>%d</PartNumber>
<ETag>%s</ETag>
</Part>`, i+1, etag)
	}
	xmlBody.WriteString(`
</CompleteMultipartUpload>`)
	body := xmlBody.String()
	bodyMD5 := md5.Sum([]byte(body))
	contentMd5 := base64.StdEncoding.EncodeToString(bodyMD5[:])

	for attempt := 0; attempt <= ossMaxRetries; attempt++ {
		timeStr := time.Now().UTC().Format(http.TimeFormat)
		callbackB64 := base64.StdEncoding.EncodeToString(pre.Data.Callback)
		ossPath := pre.Data.ObjKey
		if pre.Data.Bucket != "" {
			ossPath = pre.Data.Bucket + "/" + ossPath
		}
		authMeta := fmt.Sprintf("POST\n%s\napplication/xml\n%s\nx-oss-callback:%s\nx-oss-date:%s\nx-oss-user-agent:aliyun-sdk-js/6.6.1 Chrome 98.0.4758.80 on Windows 10 64-bit\n/%s?uploadId=%s",
			contentMd5, timeStr, callbackB64, timeStr, ossPath, pre.Data.UploadID)
		var authResp upAuthResp
		err := d.cl.request(ctx, http.MethodPost, "/file/upload/auth", nil, map[string]any{
			"auth_info": pre.Data.AuthInfo,
			"auth_meta": authMeta,
			"task_id":   pre.Data.TaskID,
		}, &authResp)
		if err != nil {
			if attempt < ossMaxRetries {
				logging.L.WarnfEvery("quark.oss_complete_auth_retry", time.Second, "[QUARK] oss complete auth failed; retry task=%q attempt=%d err=%v", pre.Data.TaskID, attempt+1, err)
				if err := sleepContext(ctx, ossRetryDelay(attempt)); err != nil {
					return err
				}
				continue
			}
			logging.L.Warnf("[QUARK] oss complete auth failed task=%q attempts=%d err=%v", pre.Data.TaskID, attempt+1, err)
			return err
		}

		reqCtx, cancel := context.WithTimeout(ctx, ossRequestTimeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, ossURL(pre)+"?uploadId="+pre.Data.UploadID, strings.NewReader(body))
		if err != nil {
			cancel()
			return err
		}
		req.Header.Set("Authorization", authResp.Data.AuthKey)
		req.Header.Set("Content-MD5", contentMd5)
		req.Header.Set("Content-Type", "application/xml")
		req.Header.Set("x-oss-callback", callbackB64)
		req.Header.Set("x-oss-date", timeStr)
		req.Header.Set("x-oss-user-agent", "aliyun-sdk-js/6.6.1 Chrome 98.0.4758.80 on Windows 10 64-bit")
		req.Header.Set("Referer", defaultReferer)
		req.Header.Set("User-Agent", defaultUserAgent)
		start := time.Now()
		resp, err := d.cl.ossClient.Do(req)
		cancel()
		d.cl.recordMetric(ctx, drive.MetricEvent{
			Operation: "oss_complete",
			Method:    req.Method,
			URL:       driverutil.URL(req.URL),
			Status:    responseStatus(resp),
			Duration:  time.Since(start).String(),
			Request:   map[string]any{"headers": driverutil.HeaderKeys(req.Header)},
			Error:     errorString(err),
		})
		if err != nil {
			if attempt < ossMaxRetries {
				logging.L.WarnfEvery("quark.oss_complete_http_retry", time.Second, "[QUARK] oss complete http failed; retry task=%q attempt=%d err=%v", pre.Data.TaskID, attempt+1, err)
				if err := sleepContext(ctx, ossRetryDelay(attempt)); err != nil {
					return err
				}
				continue
			}
			logging.L.Warnf("[QUARK] oss complete http failed task=%q attempts=%d err=%v", pre.Data.TaskID, attempt+1, err)
			return fmt.Errorf("oss complete: %w", err)
		}
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		if attempt < ossMaxRetries {
			logging.L.WarnfEvery("quark.oss_complete_status_retry", time.Second, "[QUARK] oss complete status retry task=%q attempt=%d status=%d", pre.Data.TaskID, attempt+1, resp.StatusCode)
			if err := sleepContext(ctx, ossRetryDelay(attempt)); err != nil {
				return err
			}
			continue
		}
		logging.L.Warnf("[QUARK] oss complete status failed task=%q attempts=%d status=%d", pre.Data.TaskID, attempt+1, resp.StatusCode)
		var statusErr error = uploadStatusError{op: "oss complete", status: resp.StatusCode}
		if nonRetryableUploadStatus(resp.StatusCode) {
			statusErr = drive.NonRetryable(statusErr)
		}
		return statusErr
	}
	return nil
}

func (d *Driver) uploadPart(ctx context.Context, pre *upPreResp, partNumber int, length int64, openBody func() (io.Reader, error)) (string, error) {
	// Log the host+path only: the upload URL carries an OSS signature
	// (OSSAccessKeyId/Signature/Expires) that must not reach the log.
	uploadURL := pre.Data.UploadURL
	if i := strings.IndexByte(uploadURL, '?'); i != -1 {
		uploadURL = uploadURL[:i]
	}
	logging.L.DebugfEvery("quark.upload_part.enter", time.Second, "[QUARK] upload part enter task=%q part=%d bytes=%d bucket=%q obj=%q upload_url=%q", pre.Data.TaskID, partNumber, length, pre.Data.Bucket, pre.Data.ObjKey, uploadURL)
	for attempt := 0; attempt <= ossMaxRetries; attempt++ {
		dateStr := time.Now().UTC().Format(http.TimeFormat)
		ossPath := pre.Data.ObjKey
		if pre.Data.Bucket != "" {
			ossPath = pre.Data.Bucket + "/" + ossPath
		}
		authMeta := fmt.Sprintf("PUT\n\napplication/octet-stream\n%s\nx-oss-date:%s\nx-oss-user-agent:aliyun-sdk-js/6.6.1 Chrome 98.0.4758.80 on Windows 10 64-bit\n/%s?partNumber=%d&uploadId=%s",
			dateStr, dateStr, ossPath, partNumber, pre.Data.UploadID)
		authStart := time.Now()
		var authResp upAuthResp
		err := d.cl.request(ctx, http.MethodPost, "/file/upload/auth", nil, map[string]any{
			"auth_info":   pre.Data.AuthInfo,
			"auth_meta":   authMeta,
			"task_id":     pre.Data.TaskID,
			"part_number": partNumber,
		}, &authResp)
		authDur := time.Since(authStart)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if attempt < ossMaxRetries {
				logging.L.WarnfEvery("quark.upload_part_auth_retry", time.Second, "[QUARK] upload part auth failed; retry task=%q part=%d attempt=%d err=%v", pre.Data.TaskID, partNumber, attempt+1, err)
				if err := sleepContext(ctx, ossRetryDelay(attempt)); err != nil {
					return "", err
				}
				continue
			}
			logging.L.Warnf("[QUARK] upload part auth failed task=%q part=%d attempts=%d err=%v", pre.Data.TaskID, partNumber, attempt+1, err)
			return "", err
		}

		logging.L.DebugfEvery("quark.upload_part.auth", time.Second, "[QUARK] upload part auth done task=%q part=%d auth=%s", pre.Data.TaskID, partNumber, authDur)
		ossURLStr := ossURL(pre) + "?partNumber=" + strconv.Itoa(partNumber) + "&uploadId=" + pre.Data.UploadID
		logging.L.DebugfEvery("quark.upload_part.oss_start", time.Second, "[QUARK] upload part oss put start task=%q part=%d url=%q", pre.Data.TaskID, partNumber, ossURLStr)
		ossStart := time.Now()
		bodyReader, err := openBody()
		if err != nil {
			return "", err
		}
		body := d.limiter.LimitUpload(ctx, bodyReader)
		reqCtx, cancel := context.WithTimeout(ctx, ossRequestTimeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPut, ossURLStr, body)
		if err != nil {
			cancel()
			return "", err
		}
		req.ContentLength = length
		req.Header.Set("Authorization", authResp.Data.AuthKey)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("x-oss-date", dateStr)
		req.Header.Set("x-oss-user-agent", "aliyun-sdk-js/6.6.1 Chrome 98.0.4758.80 on Windows 10 64-bit")
		req.Header.Set("Referer", defaultReferer)
		resp, err := d.cl.ossClient.Do(req)
		cancel()
		ossDur := time.Since(ossStart)
		d.cl.recordMetric(ctx, drive.MetricEvent{
			Operation: "oss_upload_part",
			Method:    req.Method,
			URL:       driverutil.URL(req.URL),
			Status:    responseStatus(resp),
			Duration:  ossDur.String(),
			Request:   map[string]any{"part_number": partNumber, "bytes": length, "headers": driverutil.HeaderKeys(req.Header)},
			Error:     errorString(err),
		})
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if attempt < ossMaxRetries {
				logging.L.WarnfEvery("quark.upload_part_http_retry", time.Second, "[QUARK] upload part http failed; retry task=%q part=%d attempt=%d err=%v", pre.Data.TaskID, partNumber, attempt+1, err)
				if err := sleepContext(ctx, ossRetryDelay(attempt)); err != nil {
					return "", err
				}
				continue
			}
			logging.L.Warnf("[QUARK] upload part http failed task=%q part=%d attempts=%d err=%v", pre.Data.TaskID, partNumber, attempt+1, err)
			return "", fmt.Errorf("upload part %d http: %w", partNumber, err)
		}
		etag := resp.Header.Get("Etag")
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if etag != "" {
				logging.L.DebugfEvery("quark.upload_part.done", time.Second, "[QUARK] upload part done task=%q part=%d bytes=%d auth=%s oss=%s", pre.Data.TaskID, partNumber, length, authDur, ossDur)
				return etag, nil
			}
			// A multipart part without an ETag cannot be completed: the ETag
			// goes into the completion body, so accepting this response would
			// persist a resume record that can never finish the upload.
			if attempt < ossMaxRetries {
				logging.L.WarnfEvery("quark.upload_part_no_etag_retry", time.Second, "[QUARK] upload part returned no ETag; retry task=%q part=%d attempt=%d", pre.Data.TaskID, partNumber, attempt+1)
				if err := sleepContext(ctx, ossRetryDelay(attempt)); err != nil {
					return "", err
				}
				continue
			}
			logging.L.Warnf("[QUARK] upload part has no ETag task=%q part=%d attempts=%d", pre.Data.TaskID, partNumber, attempt+1)
			return "", fmt.Errorf("upload part %d: response carried no ETag", partNumber)
		}
		if attempt < ossMaxRetries {
			logging.L.WarnfEvery("quark.upload_part_status_retry", time.Second, "[QUARK] upload part status retry task=%q part=%d attempt=%d status=%d", pre.Data.TaskID, partNumber, attempt+1, resp.StatusCode)
			if err := sleepContext(ctx, ossRetryDelay(attempt)); err != nil {
				return "", err
			}
			continue
		}
		logging.L.Warnf("[QUARK] upload part status failed task=%q part=%d attempts=%d status=%d", pre.Data.TaskID, partNumber, attempt+1, resp.StatusCode)
		var statusErr error = uploadStatusError{op: fmt.Sprintf("upload part %d", partNumber), status: resp.StatusCode}
		if nonRetryableUploadStatus(resp.StatusCode) {
			statusErr = drive.NonRetryable(statusErr)
		}
		return "", statusErr
	}
	return "", nil
}

type uploadStatusError struct {
	op     string
	status int
}

func (e uploadStatusError) Error() string {
	return fmt.Sprintf("%s status %d", e.op, e.status)
}

func nonRetryableUploadStatus(status int) bool {
	return status >= 400 &&
		status < 500 &&
		status != http.StatusRequestTimeout &&
		status != http.StatusTooManyRequests &&
		status != http.StatusConflict
}

func invalidResumedUploadSession(err error) bool {
	var statusErr uploadStatusError
	return errors.As(err, &statusErr) && statusErr.status == http.StatusConflict
}

func ossURL(pre *upPreResp) string {
	host := pre.Data.UploadURL
	host = strings.TrimPrefix(host, "http://")
	host = strings.TrimPrefix(host, "https://")
	if idx := strings.Index(host, "/"); idx != -1 {
		host = host[:idx]
	}
	if pre.Data.Bucket != "" {
		return fmt.Sprintf("https://%s.%s/%s", pre.Data.Bucket, host, pre.Data.ObjKey)
	}
	return fmt.Sprintf("https://%s/%s", host, pre.Data.ObjKey)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func ossRetryDelay(attempt int) time.Duration {
	return util.ExponentialBackoffWithOptions(attempt, ossRetryBaseDelay, 2*time.Minute, false)
}

// APIError is a provider business-code failure. It keeps the numeric code so
// an offline caller can classify a listing failure (auth, quota, ...) instead
// of treating every failure as transient.
type APIError struct {
	Status  int
	Code    int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("quark: api error: status=%d code=%d msg=%s", e.Status, e.Code, e.Message)
}

func apiError(resp respEnvelope) error {
	if resp.Status < 400 && resp.Code == 0 {
		return nil
	}
	switch resp.Code {
	case 23001:
		return fmt.Errorf("%w: quark: not found", drive.ErrNotFound)
	case 23004:
		return nil
	case 23008:
		return fmt.Errorf("quark: directory already exists")
	}
	return &APIError{Status: resp.Status, Code: resp.Code, Message: resp.Message}
}

// traceReadCloser reports a body read failure and the body's delivery time.
// It makes no throughput judgement itself: it reports a completed-but-slow
// body through onSlowBody and leaves the penalty thresholds to the driver, so
// the read layer's own idle and total bounds remain the only failure sources.
type traceReadCloser struct {
	io.ReadCloser
	fid        string
	offset     int64
	size       int64
	start      time.Time
	read       int64
	busy       time.Duration
	onError    func(error, int64, time.Duration)
	onSlowBody func(int64, time.Duration)
}

// errDownloadShortBody marks a body that ended before the requested range was
// complete. The provider closed the connection early, which is a transfer
// failure even though the body reported a clean EOF.
var errDownloadShortBody = errors.New("quark: download body ended early")

func (r *traceReadCloser) Read(p []byte) (int, error) {
	readStart := time.Now()
	n, err := r.ReadCloser.Read(p)
	r.busy += time.Since(readStart)
	r.read += int64(n)
	if err == io.EOF && r.size > 0 && r.read < r.size && r.onError != nil {
		// A short body only becomes visible to the read layer after the whole
		// range is assembled; reporting it here lets the driver rotate away
		// from the connection that truncated before the retry.
		r.onError(errDownloadShortBody, r.read, r.busy)
	}
	if err != nil && err != io.EOF && r.onError != nil {
		r.onError(err, r.read, r.busy)
	}
	return n, err
}

func (r *traceReadCloser) Close() error {
	err := r.ReadCloser.Close()
	logging.L.DebugfEvery("quark.read_body", time.Second, "[QUARK] ReadBody fid=%q offset=%d size=%d read=%d err=%v dur=%s provider=%s", r.fid, r.offset, r.size, r.read, err, time.Since(r.start), r.busy)
	if err == nil && r.size > 0 && r.read == r.size && r.onSlowBody != nil {
		r.onSlowBody(r.read, r.busy)
	}
	return err
}

func responseStatus(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}
