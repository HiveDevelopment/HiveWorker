package api

import (
	"bytes"
	"encoding/json"
	"hivepanel-worker/internal/allocation"
	"hivepanel-worker/internal/cell"
	"hivepanel-worker/internal/comb"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestMultipartUploadUsesFullDestinationAndSupportsLegacyDirectoryQuery(t *testing.T) {
	for _, test := range []struct{ name, query, target, relative, want string }{{"panel full path", "?path=wrong", "nested/config/settings.json", "", "nested/config/settings.json"}, {"legacy directory", "?path=nested", "", "sub/settings.json", "nested/sub/settings.json"}} {
		t.Run(test.name, func(t *testing.T) {
			data := t.TempDir()
			root := t.TempDir()
			id := "019f6a38-4bb1-70d0-9ee4-c2dacfe08e11"
			os.MkdirAll(filepath.Join(data, "cells"), 0700)
			config, _ := json.Marshal(cell.Cell{ID: id, Name: "test", Dir: root, InstallStatus: "installed"})
			os.WriteFile(filepath.Join(data, "cells", id+".json"), config, 0600)
			manager := cell.NewManager(data, t.TempDir(), comb.NewManager(t.TempDir()), nectarTestRuntime{}, allocation.NewManager(nil), nil)
			if err := manager.Load(); err != nil {
				t.Fatal(err)
			}
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			if test.target != "" {
				writer.WriteField("path", test.target)
			}
			if test.relative != "" {
				writer.WriteField("relative_path", test.relative)
			}
			file, _ := writer.CreateFormFile("file", "settings.json")
			file.Write([]byte("hello"))
			writer.Close()
			request := httptest.NewRequest("POST", "/cells/"+id+"/files/upload"+test.query, &body)
			request.SetPathValue("id", id)
			request.Header.Set("Content-Type", writer.FormDataContentType())
			response := httptest.NewRecorder()
			(&Handler{Manager: manager}).UploadFile(response, request)
			if response.Code != 200 {
				t.Fatal(response.Code, response.Body.String())
			}
			content, err := os.ReadFile(filepath.Join(root, test.want))
			if err != nil || string(content) != "hello" {
				t.Fatal("wrong destination", err)
			}
			if _, err = os.Stat(filepath.Join(root, "settings.json")); !os.IsNotExist(err) {
				t.Fatal("file landed in Cell root")
			}
		})
	}
}
