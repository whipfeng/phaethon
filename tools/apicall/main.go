// apicall —— 运维用 mTLS admin API 调用器（跳过自签校验）。
//
// 用法：
//	apicall -cert client-all.crt -key client-all.key -url https://node.phn/api/packages/pin
//	（mesh 域名固定 443，不写端口；只有直连 OS IP 时才用 admin 监听端口）
//	apicall ... -method POST -body '{"k":"v"}'
//	apicall ... -method POST -upload dist/x.pkg -field file   (multipart 上传)
package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type stringList []string

func (s *stringList) String() string { return fmt.Sprint([]string(*s)) }

func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func main() {
	cert := flag.String("cert", "client-all.crt", "mTLS 客户端证书 PEM")
	key := flag.String("key", "client-all.key", "mTLS 客户端私钥 PEM")
	url := flag.String("url", "", "目标 URL")
	method := flag.String("method", "GET", "HTTP 方法")
	body := flag.String("body", "", "JSON 请求体")
	upload := flag.String("upload", "", "multipart 上传文件路径")
	field := flag.String("field", "file", "multipart 字段名")
	var forms stringList
	flag.Var(&forms, "form", "multipart 文本字段 key=value（可重复，需配合 -upload）")
	flag.Parse()
	if *url == "" {
		fmt.Fprintln(os.Stderr, "需要 -url")
		os.Exit(2)
	}

	tlsCfg := &tls.Config{InsecureSkipVerify: true}
	if *cert != "" {
		pair, err := tls.LoadX509KeyPair(*cert, *key)
		if err != nil {
			fatal("load client cert: %v", err)
		}
		tlsCfg.Certificates = []tls.Certificate{pair}
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsCfg}, Timeout: 120 * time.Second}

	var reqBody io.Reader
	contentType := ""
	switch {
	case *upload != "":
		f, err := os.Open(*upload)
		if err != nil {
			fatal("open upload: %v", err)
		}
		defer f.Close()
		pr, pw := io.Pipe()
		mw := multipart.NewWriter(pw)
		go func() {
			var err error
			for _, kv := range forms {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					pw.CloseWithError(fmt.Errorf("无效 -form %q（需要 key=value）", kv))
					return
				}
				if err = mw.WriteField(k, v); err != nil {
					pw.CloseWithError(err)
					return
				}
			}
			part, err := mw.CreateFormFile(*field, filepath.Base(*upload))
			if err == nil {
				_, err = io.Copy(part, f)
			}
			if err == nil {
				err = mw.Close()
			}
			pw.CloseWithError(err)
		}()
		reqBody = pr
		contentType = mw.FormDataContentType()
	case *body != "":
		reqBody = bytes.NewReader([]byte(*body))
		contentType = "application/json"
	}

	req, err := http.NewRequest(*method, *url, reqBody)
	if err != nil {
		fatal("new request: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		fatal("do: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	out := map[string]interface{}{}
	out["status"] = resp.StatusCode
	var pretty json.RawMessage
	if json.Unmarshal(data, &pretty) == nil {
		out["body"] = pretty
	} else {
		out["body"] = string(data)
	}
	enc, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(enc))
	if resp.StatusCode >= 300 {
		os.Exit(1)
	}
}

func fatal(format string, args ...interface{}) {
	fmt.Fprintf(os.Stderr, "apicall: "+format+"\n", args...)
	os.Exit(1)
}
