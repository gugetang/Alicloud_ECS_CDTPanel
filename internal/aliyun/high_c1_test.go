package aliyun

import (
	"net/http"
	"testing"
)

// H-C1: doRPC must inject RegionId from the region argument (like the
// Python SDK), without mutating the caller's params and without
// overriding an explicit RegionId.
func TestHighC1DoRPCInjectsRegionId(t *testing.T) {
	var gotRegion string
	var gotAction string
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotRegion = r.URL.Query().Get("RegionId")
		gotAction = r.URL.Query().Get("Action")
		return jsonResp(200, `{"TrafficDetails": []}`), nil
	})
	c := newTestClient(rt)
	if _, err := c.GetTrafficGB(); err != nil {
		t.Fatal(err)
	}
	if gotAction != "ListCdtInternetTraffic" || gotRegion != "cn-hongkong" {
		t.Fatalf("GetTrafficGB: action=%q RegionId=%q, want cn-hongkong", gotAction, gotRegion)
	}
	// DescribeRegions passes cn-hangzhou with nil params.
	rt2 := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotRegion = r.URL.Query().Get("RegionId")
		return jsonResp(200, `{"Regions": {"Region": []}}`), nil
	})
	c2 := newTestClient(rt2)
	if _, err := c2.DescribeRegions(); err != nil {
		t.Fatal(err)
	}
	if gotRegion != "cn-hangzhou" {
		t.Fatalf("DescribeRegions: RegionId=%q, want cn-hangzhou", gotRegion)
	}
	// An explicit RegionId wins, and the caller's map is not mutated.
	params := map[string]string{"RegionId": "explicit-region"}
	rt3 := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotRegion = r.URL.Query().Get("RegionId")
		return jsonResp(200, `{}`), nil
	})
	c3 := newTestClient(rt3)
	if _, err := c3.doRPC("ecs.aliyuncs.com", "2014-05-26", "DescribeInstances", "other-region", params); err != nil {
		t.Fatal(err)
	}
	if gotRegion != "explicit-region" {
		t.Fatalf("explicit RegionId overridden: got %q", gotRegion)
	}
	if params["RegionId"] != "explicit-region" || len(params) != 1 {
		t.Fatalf("caller params mutated: %v", params)
	}
	// Nil params + region: injection still happens (no nil-map panic).
	rt4 := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotRegion = r.URL.Query().Get("RegionId")
		return jsonResp(200, `{}`), nil
	})
	c4 := newTestClient(rt4)
	if _, err := c4.doRPC("ecs.aliyuncs.com", "2014-05-26", "DescribeInstances", "cn-beijing", nil); err != nil {
		t.Fatal(err)
	}
	if gotRegion != "cn-beijing" {
		t.Fatalf("nil params: RegionId=%q, want cn-beijing", gotRegion)
	}
}
