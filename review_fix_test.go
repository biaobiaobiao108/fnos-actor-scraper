package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestActorCache(dir, name string, data []byte) error {
	sum := sha256.Sum256([]byte(name))
	return os.WriteFile(filepath.Join(dir, hex.EncodeToString(sum[:])+".json"), data, 0600)
}

func TestSearchRejectsPotentiallyTruncatedResults(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": make([]FnPerson, 50)})
	}))
	defer server.Close()
	if _, err := NewFnOSClient(server.URL, "", "", "").SearchPeople(context.Background(), "演员"); err == nil {
		t.Fatal("无法确认搜索结果完整时应报错")
	}
}

func TestEditDetailRequiresSavedFields(t *testing.T) {
	fields := map[string]any{"guid": "g", "trim_id": "LOCAL_PERSON_1", "is_official": false, "name": "演员", "name_locked": false, "biography": nil, "profile_path": nil, "biography_locked": false, "profile_path_locked": false}
	for _, missing := range []string{"name", "name_locked", "biography", "profile_path"} {
		t.Run(missing, func(t *testing.T) {
			payload := make(map[string]any)
			for k, v := range fields {
				if k != missing {
					payload[k] = v
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": payload})
			}))
			defer server.Close()
			_, err := NewFnOSClient(server.URL, "", "", "").GetEditDetail(context.Background(), "g")
			if err == nil || !strings.Contains(err.Error(), missing) {
				t.Fatalf("缺少 %s 时应报错：%v", missing, err)
			}
		})
	}
}

func TestProcessActorRechecksBeforeSave(t *testing.T) {
	for _, tc := range []struct {
		name      string
		duplicate bool
		mutate    func(map[string]any)
		wantSave  bool
	}{
		{name: "正常保存", wantSave: true},
		{name: "同名档案", duplicate: true},
		{name: "简介已填写", mutate: func(p map[string]any) { p["biography"] = "用户新简介" }},
		{name: "简介已锁定", mutate: func(p map[string]any) { p["biography_locked"] = true }},
		{name: "变为官方人物", mutate: func(p map[string]any) { p["is_official"] = true }},
		{name: "保留其他字段的新值", mutate: func(p map[string]any) { p["profile_path"] = "new-image"; p["name_locked"] = true }, wantSave: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			details, saves := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var data any
				switch r.URL.Path {
				case "/v/api/v1/person/search":
					people := []map[string]any{{"guid": "g", "name": "演员"}}
					if tc.duplicate {
						people = append(people, map[string]any{"guid": "other", "name": "演员"})
					}
					data = people
				case "/v/api/v1/person/getEditDetail":
					details++
					p := map[string]any{"guid": "g", "trim_id": "LOCAL_PERSON_1", "is_official": false, "name": "演员", "name_locked": false, "biography": "", "profile_path": "existing", "biography_locked": false, "profile_path_locked": false}
					if details > 1 && tc.mutate != nil {
						tc.mutate(p)
					}
					data = p
				case "/v/api/v1/person/saveEditDetail":
					saves++
					var p map[string]any
					if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
						t.Error(err)
					}
					wantImage := "existing"
					if tc.name == "保留其他字段的新值" {
						wantImage = "new-image"
						if p["name_locked"] != true {
							t.Errorf("姓名锁定状态未保留：%v", p)
						}
					}
					if p["biography"] != "来源简介" || p["profile_path"] != wantImage {
						t.Errorf("保存内容错误：%v", p)
					}
					data = map[string]any{}
				default:
					t.Errorf("未知请求：%s", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			}))
			defer server.Close()
			dir := t.TempDir()
			upstream := &Upstream{}
			service := NewProviderService(upstream, dir, false)
			profile := ActorProfile{Name: "演员", Biography: "来源简介", SearchedBiography: true, LookupRevision: service.lookupRevision("演员")}
			data, _ := json.Marshal(profile)
			// 先用缓存路径规则写入，避免测试依赖外部网络。
			sumPath := filepath.Join(dir, "actors")
			if err := os.MkdirAll(sumPath, 0750); err != nil {
				t.Fatal(err)
			}
			// cachedScrape 以姓名的 SHA-256 为文件名。
			if err := writeTestActorCache(sumPath, "演员", data); err != nil {
				t.Fatal(err)
			}
			item := task{name: "演员", person: &FnPerson{GUID: "g"}, hasMissingFields: true}
			err := processActor(context.Background(), NewFnOSClient(server.URL, "", "", ""), service, upstream, item, options{apply: true, cache: dir})
			if tc.wantSave && err != nil {
				t.Fatal(err)
			}
			if (saves == 1) != tc.wantSave {
				t.Fatalf("保存次数 %d，错误 %v", saves, err)
			}
			if tc.duplicate && details != 0 {
				t.Fatalf("重名时不应读取档案：%d", details)
			}
		})
	}
}

func TestFallbackPortraitAfterFirstSourceFails(t *testing.T) {
	t.Setenv("JAVDB_BASE_URL", "https://1.1.1.1")
	var imageData bytes.Buffer
	if err := png.Encode(&imageData, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	calls := 0
	upstream := &Upstream{client: &http.Client{Transport: gfriendsRoundTripper(func(r *http.Request) (*http.Response, error) {
		calls++
		body := `<a href='/actors/1' title='演员'><img class='avatar' src='https://1.1.1.1/ok.png'></a>`
		if r.URL.Path == "/ok.png" {
			body = imageData.String()
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}}
	service := NewProviderService(upstream, t.TempDir(), false)
	previous := &ActorProfile{ImageCandidates: []PortraitCandidate{{URL: "https://1.1.1.1/broken.png", Source: "Gfriends"}}}
	image, source, err := service.fetchFallbackPortrait(context.Background(), "演员", nil, previous, t.TempDir(), false)
	if err != nil || len(image) == 0 || source != "JavDB" || calls != 2 {
		t.Fatalf("回退失败：source=%s calls=%d err=%v", source, calls, err)
	}
}
