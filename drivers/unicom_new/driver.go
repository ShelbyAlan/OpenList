package unicomnew

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

type NewUnicom struct {
	model.Storage
	Addition

	httpClient *http.Client

	authMu     sync.RWMutex
	cloudToken string

	metaMu   sync.Mutex
	vipLevel string
	classify map[string]string // ext -> fileType code
	zoneURL  string
}

var (
	_ driver.Driver      = (*NewUnicom)(nil)
	_ driver.WithDetails = (*NewUnicom)(nil)
	_ driver.Mkdir       = (*NewUnicom)(nil)
	_ driver.Move        = (*NewUnicom)(nil)
	_ driver.Rename      = (*NewUnicom)(nil)
	_ driver.Copy        = (*NewUnicom)(nil)
	_ driver.Remove      = (*NewUnicom)(nil)
	_ driver.Put         = (*NewUnicom)(nil)
)

func (d *NewUnicom) Config() driver.Config {
	return config
}

func (d *NewUnicom) GetAddition() driver.Additional {
	return &d.Addition
}

func (d *NewUnicom) Init(ctx context.Context) error {
	if strings.TrimSpace(d.Token) == "" {
		return errors.New("unicom token is required (format: token#appid)")
	}
	if d.httpClient == nil {
		d.httpClient = &http.Client{}
	}
	if d.RootFolderID == "" || d.RootFolderID == "/" {
		d.RootFolderID = "0"
	}
	d.authMu.Lock()
	d.cloudToken = ""
	d.authMu.Unlock()
	d.metaMu.Lock()
	d.vipLevel = ""
	d.classify = nil
	d.zoneURL = ""
	d.metaMu.Unlock()

	// Establish the cloud session eagerly so that a bad token fails at mount time.
	if _, err := d.ensureToken(ctx); err != nil {
		return fmt.Errorf("unicom login: %w", err)
	}
	// QueryCloudUsageInfo validates the session and gives us vipLevel (needed by DeleteFile).
	if _, err := d.fetchUsage(ctx); err != nil {
		return fmt.Errorf("unicom query usage: %w", err)
	}
	return nil
}

func (d *NewUnicom) Drop(ctx context.Context) error {
	d.authMu.Lock()
	d.cloudToken = ""
	d.authMu.Unlock()
	d.metaMu.Lock()
	d.classify = nil
	d.zoneURL = ""
	d.metaMu.Unlock()
	return nil
}

func (d *NewUnicom) resolveDirID(dir model.Obj) string {
	if dir != nil {
		if id := dir.GetID(); id != "" && id != "/" {
			return id
		}
	}
	if d.RootFolderID == "" || d.RootFolderID == "/" {
		return "0"
	}
	return d.RootFolderID
}

func (d *NewUnicom) sortRule() int {
	switch d.SortBy {
	case "name_asc":
		return 1
	case "name_desc":
		return 2
	case "size_asc":
		return 3
	case "size_desc":
		return 4
	case "time_asc":
		return 5
	case "time_desc":
		return 6
	default:
		return 0
	}
}

// List returns files/folders under dir via QueryAllFiles.
func (d *NewUnicom) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	parentID := d.resolveDirID(dir)
	sortRule := d.sortRule()
	const pageSize = 100
	res := make([]model.Obj, 0, pageSize)
	for pageNum := 0; ; pageNum++ {
		raw, err := d.call(ctx, "QueryAllFiles", map[string]any{
			"spaceType":         "0",
			"parentDirectoryId": parentID,
			"pageNum":           pageNum,
			"pageSize":          pageSize,
			"sortRule":          sortRule,
			"clientId":          unicomClientID,
		})
		if err != nil {
			return nil, err
		}
		var data queryAllFilesResp
		if err := json.Unmarshal(raw, &data); err != nil {
			return nil, fmt.Errorf("decode file list: %w (%s)", err, snippet(raw))
		}
		for _, f := range data.Files {
			res = append(res, f.toObject())
		}
		if len(data.Files) < pageSize {
			break
		}
		if pageNum >= 10000 {
			break
		}
	}
	return res, nil
}

// Link asks the dispatcher for a direct download URL. The returned URL can be
// fetched without extra credentials (it expires after roughly two hours).
func (d *NewUnicom) Link(ctx context.Context, file model.Obj, args model.LinkArgs) (*model.Link, error) {
	if file.IsDir() {
		return nil, errs.NotFile
	}
	fid := ""
	if obj, ok := file.(*Object); ok {
		fid = obj.FID
	}
	if fid == "" {
		return nil, fmt.Errorf("unicom file %q has no fid; cannot build download link", file.GetName())
	}
	raw, err := d.call(ctx, "GetDownloadUrl", map[string]any{
		"fidList":  []string{fid},
		"clientId": unicomClientID,
	})
	if err != nil {
		return nil, err
	}
	var items []downloadURLItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("decode download url: %w (%s)", err, snippet(raw))
	}
	for _, it := range items {
		if it.DownloadURL != "" {
			expiration := 90 * time.Minute
			return &model.Link{
				URL:        it.DownloadURL,
				Expiration: &expiration,
			}, nil
		}
	}
	return nil, errors.New("unicom GetDownloadUrl returned no downloadUrl")
}

func (d *NewUnicom) MakeDir(ctx context.Context, parentDir model.Obj, dirName string) error {
	_, err := d.call(ctx, "CreateDirectory", map[string]any{
		"isCouldRepeat":     "1",
		"spaceType":         "0",
		"parentDirectoryId": d.resolveDirID(parentDir),
		"directoryName":     dirName,
		"clientId":          unicomClientID,
	})
	if err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.Code == "130007" {
			// Directory already exists.
			return nil
		}
		return err
	}
	return nil
}

func (d *NewUnicom) Move(ctx context.Context, srcObj, dstDir model.Obj) error {
	dirList := make([]string, 0, 1)
	fileList := make([]string, 0, 1)
	if srcObj.IsDir() {
		dirList = append(dirList, srcObj.GetID())
	} else {
		fileList = append(fileList, srcObj.GetID())
	}
	_, err := d.call(ctx, "MoveFile", map[string]any{
		"targetDirId": d.resolveDirID(dstDir),
		"sourceType":  "0",
		"targetType":  "0",
		"dirList":     dirList,
		"fileList":    fileList,
		"secret":      false,
		"clientId":    unicomClientID,
	})
	return err
}

func (d *NewUnicom) Copy(ctx context.Context, srcObj, dstDir model.Obj) error {
	dirList := make([]string, 0, 1)
	fileList := make([]string, 0, 1)
	if srcObj.IsDir() {
		dirList = append(dirList, srcObj.GetID())
	} else {
		fileList = append(fileList, srcObj.GetID())
	}
	_, err := d.call(ctx, "CopyFile", map[string]any{
		"targetDirId": d.resolveDirID(dstDir),
		"sourceType":  "0",
		"targetType":  "0",
		"dirList":     dirList,
		"fileList":    fileList,
		"secret":      false,
		"clientId":    unicomClientID,
	})
	return err
}

func (d *NewUnicom) Rename(ctx context.Context, srcObj model.Obj, newName string) error {
	objType := 1
	fileType := d.fileTypeForName(newName)
	if srcObj.IsDir() {
		objType = 0
		fileType = "0"
	}
	_, err := d.call(ctx, "RenameFileOrDirectory", map[string]any{
		"spaceType": "0",
		"type":      objType,
		"fileType":  fileType,
		"id":        srcObj.GetID(),
		"name":      newName,
		"clientId":  unicomClientID,
	})
	return err
}

func (d *NewUnicom) Remove(ctx context.Context, obj model.Obj) error {
	dirList := make([]string, 0, 1)
	fileList := make([]string, 0, 1)
	if obj.IsDir() {
		dirList = append(dirList, obj.GetID())
	} else {
		fileList = append(fileList, obj.GetID())
	}
	_, err := d.call(ctx, "DeleteFile", map[string]any{
		"spaceType": "0",
		"vipLevel":  d.currentVipLevel(),
		"dirList":   dirList,
		"fileList":  fileList,
		"clientId":  unicomClientID,
	})
	return err
}

func (d *NewUnicom) GetDetails(ctx context.Context) (*model.StorageDetails, error) {
	u, err := d.fetchUsage(ctx)
	if err != nil {
		return nil, err
	}
	total, _ := strconv.ParseInt(u.UsageInfo.ByteTotalSize.String(), 10, 64)
	if total <= 0 {
		total, _ = strconv.ParseInt(u.UsageInfo.TotalSize.String(), 10, 64)
	}
	used := u.UsageInfo.ByteUsedSize
	if used <= 0 {
		used = u.UsageInfo.UsedSize
	}
	return &model.StorageDetails{
		DiskUsage: model.DiskUsage{
			TotalSpace: total,
			UsedSpace:  used,
		},
	}, nil
}
