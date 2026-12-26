package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	innertubePlayerURL = "https://www.youtube.com/youtubei/v1/player?prettyPrint=false"
	headSeqMaxTries    = 3
)

type InnertubeClient struct {
	ClientName        string `json:"clientName"`
	ClientVersion     string `json:"clientVersion"`
	DeviceMake        string `json:"deviceMake,omitempty"`
	DeviceModel       string `json:"deviceModel,omitempty"`
	AndroidSdkVersion int    `json:"androidSdkVersion,omitempty"`
	UserAgent         string `json:"userAgent,omitempty"`
	OsName            string `json:"osName,omitempty"`
	OsVersion         string `json:"osVersion,omitempty"`
	Hl                string `json:"hl"`

	// Value for the X-YouTube-Client-Name header
	ID int `json:"-"`
}

type innertubePlayerRequest struct {
	Context struct {
		Client InnertubeClient `json:"client"`
	} `json:"context"`
	VideoID        string `json:"videoId"`
	ContentCheckOk bool   `json:"contentCheckOk"`
	RacyCheckOk    bool   `json:"racyCheckOk"`
}

/*
Clients which return adaptive format URLs that are usable as-is, needing
neither a PO Token nor the JS n-challenge to be solved. In order of preference.
None of them support cookies, so they do not work for members only streams.
Credit to yt-dlp devs for the client info. If downloads begin to fail with 403s
or no URLs being found, check yt-dlp for updated values.
*/
var directURLClients = []InnertubeClient{
	{
		ClientName:    "VISIONOS",
		ClientVersion: "1.02",
		DeviceMake:    "Apple",
		DeviceModel:   "RealityDevice17,1",
		UserAgent:     "Mozilla/5.0 (Macintosh; Intel Mac OS X 15_7_3) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/26.0 Safari/605.1.15",
		OsName:        "visionOS",
		OsVersion:     "26.5.23O471",
		Hl:            "en",
		ID:            101,
	},
	{
		ClientName:        "ANDROID_VR",
		ClientVersion:     "1.65.10",
		DeviceMake:        "Oculus",
		DeviceModel:       "Quest 3",
		AndroidSdkVersion: 32,
		UserAgent:         "com.google.android.apps.youtube.vr.oculus/1.65.10 (Linux; U; Android 12L; eureka-user Build/SQ3A.220605.009.A1) gzip",
		OsName:            "Android",
		OsVersion:         "12L",
		Hl:                "en",
		ID:                28,
	},
}

func (di *DownloadInfo) DownloadClientPlayerResponse(itClient InnertubeClient) (*PlayerResponse, error) {
	reqData := innertubePlayerRequest{
		VideoID:        di.VideoID,
		ContentCheckOk: true,
		RacyCheckOk:    true,
	}
	reqData.Context.Client = itClient

	data, err := json.Marshal(reqData)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest("POST", innertubePlayerURL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", itClient.UserAgent)
	req.Header.Set("Origin", "https://www.youtube.com")
	req.Header.Set("X-YouTube-Client-Name", strconv.Itoa(itClient.ID))
	req.Header.Set("X-YouTube-Client-Version", itClient.ClientVersion)

	// Without visitor data, YouTube responds with "Sign in to confirm you're not a bot"
	if di.Ytcfg != nil && len(di.Ytcfg.VisitorData) > 0 {
		req.Header.Set("X-Goog-Visitor-Id", di.Ytcfg.VisitorData)
	}

	// These clients do not support cookies
	noCookieClient := *client
	noCookieClient.Jar = nil

	resp, err := noCookieClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("returned non-200 status code %d", resp.StatusCode)
	}

	respData, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	pr := &PlayerResponse{}
	err = json.Unmarshal(respData, pr)
	if err != nil {
		return nil, err
	}

	if pr.PlayabilityStatus.Status != PlayableOk {
		return nil, fmt.Errorf("playability status %s: %s", pr.PlayabilityStatus.Status, pr.PlayabilityStatus.Reason)
	}

	return pr, nil
}

// Get fragment URL templates from the adaptive formats of a player response
func GetUrlsFromAdaptiveFormats(pr *PlayerResponse) map[int]string {
	urls := make(map[int]string)

	for _, f := range pr.StreamingData.AdaptiveFormats {
		if len(f.URL) == 0 || !IsFragmented(f.URL) {
			continue
		}

		urls[f.Itag] = strings.ReplaceAll(f.URL, "%", "%%") + "&sq=%d"
	}

	return urls
}

// Adaptive formats do not list their fragments like a DASH manifest does,
// so ask the server for the latest sequence number. Returns -1 on failure.
func GetHeadSeqnum(urlTemplate string) int {
	fragUrl := strings.ReplaceAll(strings.TrimSuffix(urlTemplate, "&sq=%d"), "%%", "%")

	for i := 0; i < headSeqMaxTries; i++ {
		if i > 0 {
			time.Sleep(time.Second)
		}

		resp, err := client.Head(fragUrl)
		if err != nil {
			LogDebug("Error getting latest sequence number: %s", err)
			continue
		}
		resp.Body.Close()

		seq, err := strconv.Atoi(resp.Header.Get("X-Head-Seqnum"))
		if resp.StatusCode == http.StatusOK && err == nil {
			return seq
		}
		LogDebug("Could not get latest sequence number, status code %d", resp.StatusCode)
	}

	return -1
}

// Try each of the direct URL clients until one gives us working URLs.
// Returns the URLs and the latest sequence number.
func (di *DownloadInfo) GetUrlsFromDirectClients() (map[int]string, int) {
	for _, itClient := range directURLClients {
		pr, err := di.DownloadClientPlayerResponse(itClient)
		if err != nil {
			LogDebug("Error getting %s player response: %s", itClient.ClientName, err)
			continue
		}

		urls := GetUrlsFromAdaptiveFormats(pr)
		if len(urls) == 0 {
			LogDebug("No usable URLs in %s player response", itClient.ClientName)
			continue
		}

		// Any format will do, but audio always exists in practice
		testUrl, ok := urls[AudioItag]
		if !ok {
			for _, testUrl = range urls {
				break
			}
		}

		lastSq := GetHeadSeqnum(testUrl)
		if lastSq < 0 {
			LogDebug("URLs from %s player response do not work", itClient.ClientName)
			continue
		}

		LogDebug("Using URLs from %s player response", itClient.ClientName)
		return urls, lastSq
	}

	return nil, -1
}
