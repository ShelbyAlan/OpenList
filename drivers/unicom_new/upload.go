package unicomnew

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

const (
	unicomUploadPartSize = 8 << 20
	unicomUploadChannel  = "wocloud"
	unicomUploadZoneFB   = "https://tjupload.pan.wo.cn"
	unicomUploadPath     = "/openapi/client/upload2C"
)

// Put uploads a file with the cloud drive upload2C protocol: the file is sent
// in 8 MiB parts to the account's upload zone, each part carrying the same
// encrypted file metadata.
func (d *NewUnicom) Put(ctx context.Context, dstDir model.Obj, stream model.FileStreamer, up driver.UpdateProgress) error {
	token, err := d.ensureToken(ctx)
	if err != nil {
		return err
	}
	zoneURL, err := d.ensureZoneURL(ctx)
	if err != nil {
		return err
	}
	// Load server-side file classification once; failures fall back to static rules.
	_ = d.ensureClassify(ctx)

	name := stream.GetName()
	size := stream.GetSize()
	dirID := d.resolveDirID(dstDir)
	fileType := d.fileTypeForName(name)

	totalPart := (size + unicomUploadPartSize - 1) / unicomUploadPartSize
	if totalPart < 1 {
		totalPart = 1
	}
	batchNo := time.Now().Format("20060102150405")
	uniqueID := strconv.FormatInt(time.Now().UnixMilli(), 10)
	fileInfo := map[string]any{
		"spaceType":   "0",
		"directoryId": dirID,
		"batchNo":     batchNo,
		"fileName":    name,
		"fileSize":    size,
		"fileType":    fileType,
	}
	infoBytes, err := json.Marshal(fileInfo)
	if err != nil {
		return err
	}
	encInfo, err := aesEncryptString(string(infoBytes), token)
	if err != nil {
		return fmt.Errorf("encrypt upload fileInfo: %w", err)
	}

	uploadURL := strings.TrimRight(zoneURL, "/") + unicomUploadPath
	progress := &uploadProgressReader{r: stream, total: size, up: up}
	mimetype := stream.GetMimetype()
	if mimetype == "" {
		mimetype = "application/octet-stream"
	}

	finished := int64(0)
	for partIndex := int64(1); partIndex <= totalPart; partIndex++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		partLen := int64(unicomUploadPartSize)
		if partIndex == totalPart {
			partLen = size - finished
			if partLen < 0 {
				partLen = 0
			}
		}

		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fields := [][2]string{
			{"uniqueId", uniqueID},
			{"accessToken", token},
			{"fileName", name},
			{"psToken", "undefined"},
			{"fileSize", strconv.FormatInt(size, 10)},
			{"totalPart", strconv.FormatInt(totalPart, 10)},
			{"channel", unicomUploadChannel},
			{"directoryId", dirID},
			{"fileInfo", encInfo},
			{"partSize", strconv.FormatInt(partLen, 10)},
			{"partIndex", strconv.FormatInt(partIndex, 10)},
		}
		for _, kv := range fields {
			if err := mw.WriteField(kv[0], kv[1]); err != nil {
				return fmt.Errorf("write upload form field %s: %w", kv[0], err)
			}
		}
		partHeader := make(textproto.MIMEHeader)
		partHeader.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, escapeQuotes(name)))
		partHeader.Set("Content-Type", mimetype)
		pw, err := mw.CreatePart(partHeader)
		if err != nil {
			return fmt.Errorf("create upload file part: %w", err)
		}
		if partLen > 0 {
			if _, err := io.CopyN(pw, progress, partLen); err != nil {
				return fmt.Errorf("read upload stream (part %d/%d): %w", partIndex, totalPart, err)
			}
		}
		if err := mw.Close(); err != nil {
			return fmt.Errorf("close multipart writer: %w", err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, &buf)
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Origin", "https://pan.wo.cn")
		req.Header.Set("Referer", "https://pan.wo.cn/")
		req.Header.Set("User-Agent", unicomWebUA)
		req.Header.Set("Accept", "application/json, text/plain, */*")

		res, err := d.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("upload part %d/%d: %w", partIndex, totalPart, err)
		}
		respBody, readErr := io.ReadAll(io.LimitReader(res.Body, 256<<10))
		res.Body.Close()
		if readErr != nil {
			return fmt.Errorf("read upload response (part %d/%d): %w", partIndex, totalPart, readErr)
		}
		if res.StatusCode != http.StatusOK {
			return fmt.Errorf("upload part %d/%d http %d: %s", partIndex, totalPart, res.StatusCode, snippet(respBody))
		}
		var ur upload2CResp
		if err := json.Unmarshal(respBody, &ur); err != nil {
			return fmt.Errorf("decode upload response (part %d/%d): %w (%s)", partIndex, totalPart, err, snippet(respBody))
		}
		if ur.Code != "0000" {
			return fmt.Errorf("upload part %d/%d failed: [%s] %s", partIndex, totalPart, ur.Code, ur.Msg)
		}
		finished += partLen
	}
	if up != nil && size == 0 {
		up(100)
	}
	return nil
}

type uploadProgressReader struct {
	r      io.Reader
	total  int64
	offset int64
	up     driver.UpdateProgress
}

func (p *uploadProgressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.offset += int64(n)
		if p.up != nil && p.total > 0 {
			p.up(float64(p.offset) * 100 / float64(p.total))
		}
	}
	return n, err
}

func escapeQuotes(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, `"`, `\"`)
}

func (d *NewUnicom) ensureZoneURL(ctx context.Context) (string, error) {
	d.metaMu.Lock()
	defer d.metaMu.Unlock()
	if d.zoneURL != "" {
		return d.zoneURL, nil
	}
	raw, err := d.callKeyMode(ctx, "GetZoneInfo", map[string]any{
		"appId":    "10000001",
		"clientId": unicomClientID,
	})
	if err != nil {
		// Keep a sensible default; the upload request will report the real error.
		d.zoneURL = unicomUploadZoneFB
		return d.zoneURL, nil
	}
	var z zoneInfoResp
	if err := json.Unmarshal(raw, &z); err != nil || z.URL == "" {
		d.zoneURL = unicomUploadZoneFB
		return d.zoneURL, nil
	}
	d.zoneURL = strings.TrimRight(z.URL, "/")
	return d.zoneURL, nil
}

func (d *NewUnicom) ensureClassify(ctx context.Context) error {
	d.metaMu.Lock()
	defer d.metaMu.Unlock()
	if d.classify != nil {
		return nil
	}
	raw, err := d.callKeyMode(ctx, "ClassifyRule", map[string]any{"clientId": unicomClientID})
	if err != nil {
		return err
	}
	var cr classifyRuleResp
	if err := json.Unmarshal(raw, &cr); err != nil {
		return fmt.Errorf("decode classify rule: %w", err)
	}
	m := make(map[string]string, len(cr.FileTypes))
	for ext, v := range cr.FileTypes {
		if ext == "" || v.Type == "" {
			continue
		}
		m[strings.ToLower(ext)] = v.Type
	}
	d.classify = m
	return nil
}

func (d *NewUnicom) fileTypeForName(name string) string {
	ext := strings.TrimPrefix(strings.ToLower(path.Ext(name)), ".")
	if ext != "" {
		d.metaMu.Lock()
		cached, ok := d.classify[ext]
		d.metaMu.Unlock()
		if ok && cached != "" {
			return cached
		}
	}
	return staticFileType(ext)
}

var staticFileTypes = map[string]string{
	// image
	"jpg": "1", "jpeg": "1", "png": "1", "bmp": "1", "gif": "1", "tiff": "1", "tif": "1",
	"webp": "1", "heic": "1", "heif": "1", "ico": "1", "psd": "1", "raw": "1", "svg": "1", "livp": "1",
	// video
	"mp4": "2", "mkv": "2", "avi": "2", "mov": "2", "flv": "2", "wmv": "2", "rmvb": "2",
	"rm": "2", "webm": "2", "m4v": "2", "3gp": "2", "ts": "2", "mpg": "2", "mpeg": "2", "vob": "2",
	// audio
	"mp3": "3", "wav": "3", "flac": "3", "aac": "3", "ogg": "3", "m4a": "3", "ape": "3", "wma": "3", "opus": "3",
	// documents / text
	"txt": "4", "pdf": "4", "doc": "4", "docx": "4", "xls": "4", "xlsx": "4", "ppt": "4", "pptx": "4",
	"csv": "4", "md": "4", "json": "4", "xml": "4", "html": "4", "htm": "4", "epub": "4", "mobi": "4",
}

func staticFileType(ext string) string {
	if t, ok := staticFileTypes[ext]; ok {
		return t
	}
	return "5"
}
