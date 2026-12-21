package unicomnew

import (
	"encoding/json"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

// Object is a file or folder returned by the Unicom cloud drive dispatcher.
// ID is the value used by delete/move/rename (the "id" field of QueryAllFiles),
// while FID is the value required by GetDownloadUrl (the "fid" field).
type Object struct {
	model.ObjThumb
	FID      string
	FileType string
	ParentID string
}

func (o *Object) Unwrap() model.Obj {
	return o
}

// apiFile mirrors the entries of QueryAllFiles "files".
type apiFile struct {
	Fid               string `json:"fid"`
	ID                string `json:"id"`
	Name              string `json:"name"`
	Size              int64  `json:"size"`
	Type              int    `json:"type"`
	FileType          string `json:"fileType"`
	CreateTime        string `json:"createTime"`
	ModifyTime        string `json:"modifyTime"`
	ThumbURL          string `json:"thumbUrl"`
	PreviewURL        string `json:"previewUrl"`
	ParentDirectoryID string `json:"parentDirectoryId"`
	Sha256            string `json:"sha256"`
	FileVersion       any    `json:"fileVersion"`
}

type queryAllFilesResp struct {
	Files      []apiFile `json:"files"`
	SystemDirs []struct {
		DirName string `json:"dirName"`
		DirType string `json:"dirType"`
	} `json:"systemDirs"`
}

type downloadURLItem struct {
	Fid         string `json:"fid"`
	DownloadURL string `json:"downloadUrl"`
}

type createDirResp struct {
	ID string `json:"id"`
}

type loginResp struct {
	Code     json.RawMessage `json:"code"`
	Desc     string          `json:"desc"`
	Dsc      string          `json:"dsc"`
	Msg      string          `json:"msg"`
	EcsToken string          `json:"ecs_token"`
}

type ticketResp struct {
	RspCode string `json:"rsp_code"`
	RspDesc string `json:"rsp_desc"`
	Code    any    `json:"code"`
	Ticket  string `json:"ticket"`
	Msg     string `json:"msg"`
}

type cloudLoginResp struct {
	Token    string `json:"token"`
	Phone    string `json:"phone"`
	CityCode string `json:"cityCode"`
}

type usageResp struct {
	Code      string `json:"code"`
	VipLevel  string `json:"vipLevel"`
	UsageInfo struct {
		TotalSize     json.Number `json:"totalSize"`
		UsedSize      int64       `json:"usedSize"`
		ByteUsedSize  int64       `json:"byteUsedSize"`
		ByteTotalSize json.Number `json:"byteTotalSize"`
	} `json:"usageInfo"`
}

type classifyRuleResp struct {
	FileTypes map[string]struct {
		SubType string `json:"subType"`
		Ability string `json:"ability"`
		Type    string `json:"type"`
	} `json:"fileTypes"`
}

type zoneInfoResp struct {
	URL string `json:"url"`
}

type upload2CResp struct {
	Code string `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		Fid         string `json:"fid"`
		FileVersion any    `json:"fileVersion"`
		WcFileID    string `json:"wcFileId"`
	} `json:"data"`
}

func (f apiFile) toObject() *Object {
	mod := parseUnicomTime(f.ModifyTime)
	if mod.IsZero() {
		mod = parseUnicomTime(f.CreateTime)
	}
	return &Object{
		ObjThumb: model.ObjThumb{
			Object: model.Object{
				ID:       f.ID,
				Name:     f.Name,
				Size:     f.Size,
				Modified: mod,
				Ctime:    parseUnicomTime(f.CreateTime),
				IsFolder: f.Type == 0,
			},
			Thumbnail: model.Thumbnail{
				Thumbnail: f.ThumbURL,
			},
		},
		FID:      f.Fid,
		FileType: f.FileType,
		ParentID: f.ParentDirectoryID,
	}
}

func parseUnicomTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	loc := time.FixedZone("CST", 8*60*60)
	for _, layout := range []string{"20060102150405", "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t
		}
	}
	return time.Time{}
}
