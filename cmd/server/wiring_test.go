package main

import (
	"testing"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/aliyun"
)

// TestOwnedRegionViews: discover-regions 的 owned 合并逻辑（N4）：
// 全量列表里有的区域带 owned:true；不在全量里的 id 补最小对象。
func TestOwnedRegionViews(t *testing.T) {
	regions := []aliyun.Region{
		{RegionID: "cn-hongkong", LocalName: "中国香港", Endpoint: "ecs.cn-hongkong.aliyuncs.com"},
		{RegionID: "cn-beijing", LocalName: "北京", Endpoint: "ecs.cn-beijing.aliyuncs.com"},
	}
	owned := ownedRegionViews(regions, []string{"cn-hongkong", "xx-unknown"})
	if len(owned) != 2 {
		t.Fatalf("owned 长度 = %d, 期望 2", len(owned))
	}
	if owned[0]["region_id"] != "cn-hongkong" || owned[0]["local_name"] != "中国香港" ||
		owned[0]["endpoint"] != "ecs.cn-hongkong.aliyuncs.com" || owned[0]["owned"] != true {
		t.Fatalf("owned[0] = %v", owned[0])
	}
	if owned[1]["region_id"] != "xx-unknown" || owned[1]["local_name"] != "xx-unknown" ||
		owned[1]["endpoint"] != "" || owned[1]["owned"] != true {
		t.Fatalf("owned[1] = %v, 未知 id 应补 {local_name: id, endpoint: \"\"}", owned[1])
	}
	if got := ownedRegionViews(regions, nil); got == nil || len(got) != 0 {
		t.Fatalf("空 owned 应返回空数组而非 nil: %#v", got)
	}
}
