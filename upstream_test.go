package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRequestLimiterOverlapsRequestsWithinGlobalBudget(t *testing.T) {
	limiter := newRequestLimiter(5*time.Millisecond, 4)
	var inFlight, maxInFlight int32
	var wg sync.WaitGroup
	started := time.Now()
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := limiter.acquire(context.Background())
			if err != nil {
				t.Errorf("获取请求配额失败：%v", err)
				return
			}
			current := atomic.AddInt32(&inFlight, 1)
			for {
				observed := atomic.LoadInt32(&maxInFlight)
				if current <= observed || atomic.CompareAndSwapInt32(&maxInFlight, observed, current) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			atomic.AddInt32(&inFlight, -1)
			release()
		}()
	}
	wg.Wait()
	elapsed := time.Since(started)
	if peak := atomic.LoadInt32(&maxInFlight); peak < 2 || peak > 4 {
		t.Fatalf("在途请求峰值异常：%d", peak)
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("请求没有重叠执行，耗时 %s", elapsed)
	}
	t.Logf("40 个请求耗时 %s，在途峰值 %d", elapsed.Round(time.Millisecond), atomic.LoadInt32(&maxInFlight))
}

func TestHostLimitsProtectRiskSensitiveSources(t *testing.T) {
	cdn := defaultHostLimits("raw.githubusercontent.com")
	javdb := defaultHostLimits("javdb570.com")
	wiki := defaultHostLimits("www.wikidata.org")
	if cdn.maxInFlight <= javdb.maxInFlight || cdn.interval >= javdb.interval {
		t.Fatalf("图片 CDN 应比 JavDB 宽松：cdn=%+v javdb=%+v", cdn, javdb)
	}
	if javdb.maxInFlight != 1 || javdb.interval < 2*time.Second {
		t.Fatalf("JavDB 应保持单请求和至少 2 秒间隔：%+v", javdb)
	}
	if wiki.maxInFlight != 1 || wiki.interval < time.Second {
		t.Fatalf("Wikimedia 应保持单请求和至少 1 秒间隔：%+v", wiki)
	}
}

func TestRequestLimiterAppliesPerHostBudget(t *testing.T) {
	limiter := newRequestLimiterWithHosts(time.Millisecond, 8, func(string) upstreamHostLimits {
		return upstreamHostLimits{interval: 25 * time.Millisecond, maxInFlight: 1}
	})
	started := time.Now()
	for range 3 {
		release, err := limiter.acquire(context.Background(), "slow.example")
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	if elapsed := time.Since(started); elapsed < 45*time.Millisecond {
		t.Fatalf("同一主机的请求没有被间隔开：%s", elapsed)
	}
}

func TestUpstreamPauseStillBlocksRequestsUntilReset(t *testing.T) {
	requests := 0
	upstream := &Upstream{client: &http.Client{Transport: gfriendsRoundTripper(func(r *http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("限流")), Request: r}, nil
	})}}
	_, err := upstream.Get(context.Background(), "https://1.1.1.1/a", nil, 1024)
	if err == nil || !isBatchPauseError(err) {
		t.Fatalf("429 应暂停批次：%v", err)
	}
	if requests != 3 {
		t.Fatalf("429 应有限重试后停止，实际请求 %d 次", requests)
	}
	_, err = upstream.Get(context.Background(), "https://1.1.1.1/b", nil, 1024)
	if err == nil || !isBatchPauseError(err) {
		t.Fatalf("暂停后请求应被拒绝：%v", err)
	}
	upstream.ResetPause()
	_, err = upstream.Get(context.Background(), "https://1.1.1.1/c", nil, 1024)
	if err == nil || !isBatchPauseError(err) {
		t.Fatalf("恢复后应允许重新探测并再次得到 429：%v", err)
	}
	if requests != 6 {
		t.Fatalf("恢复后未重新请求：%d", requests)
	}
}

func TestPortraitCacheAvoidsRepeatDownload(t *testing.T) {
	var source bytes.Buffer
	picture := image.NewNRGBA(image.Rect(0, 0, 8, 8))
	for y := range 8 {
		for x := range 8 {
			picture.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 30), G: uint8(y * 30), B: 80, A: 255})
		}
	}
	if err := png.Encode(&source, picture); err != nil {
		t.Fatal(err)
	}
	imageData := source.Bytes()
	requests := 0
	upstream := &Upstream{client: &http.Client{Transport: gfriendsRoundTripper(func(r *http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(imageData)), Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(imageData)), Request: r}, nil
	})}}
	directory := t.TempDir()
	address := "https://1.1.1.1/portrait.png"
	first, err := fetchPortrait(context.Background(), upstream, address, directory, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) < 2 || first[0] != 0xFF || first[1] != 0xD8 {
		t.Fatalf("输出不是 JPEG：%x", first[:2])
	}
	second, err := fetchPortrait(context.Background(), upstream, address, directory, false)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("缓存结果与首次处理结果不一致")
	}
	if requests != 1 {
		t.Fatalf("重复处理仍下载了来源图片：%d", requests)
	}
	if _, err := fetchPortrait(context.Background(), upstream, address, directory, true); err != nil {
		t.Fatal(err)
	}
	if requests != 2 {
		t.Fatalf("--refresh 应绕过头像缓存：%d", requests)
	}
}
