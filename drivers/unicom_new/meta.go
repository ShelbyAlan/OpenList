package unicomnew

import (
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

// Addition holds the user-facing configuration of the "新联通云盘" driver.
type Addition struct {
	driver.RootID
	// Token is the Unicom App account credential in the form "token#appid".
	// token is the token_online value captured from the China Unicom App
	// (POST https://loginxhm.10010.com/mobileService/onLine.htm).
	Token  string `json:"token" type:"text" required:"true" help:"联通App账号，格式 token#appid（token 为 onLine.htm 请求体里的 token_online，appid 可省略使用默认值）"`
	SortBy string `json:"sort_by" type:"select" options:"default,name_asc,name_desc,time_asc,time_desc,size_asc,size_desc" default:"default" help:"服务端排序方式，default 保持联通云盘默认排序"`
}

var config = driver.Config{
	Name:              "新联通云盘",
	DefaultRoot:       "0",
	LocalSort:         false,
	NoOverwriteUpload: true,
}

func init() {
	op.RegisterDriver(func() driver.Driver {
		return &NewUnicom{}
	})
}
