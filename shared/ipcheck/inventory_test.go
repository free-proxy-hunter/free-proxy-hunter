package ipcheck

import "testing"

// 这一组用例锁定「库存不该出现的地址」判定。此前的两份实现都只覆盖
// 127/10/192.168/0，漏掉 172.16/12（RFC1918 最大一块）、169.254/16
// 与 100.64/10（CGNAT）——它们会以「可用代理」身份入库并派发给客户，
// 客户端从公网连不上，表现为「池里有货但全部失败」。

func TestIsLocalInventoryIP_PrivateRanges(t *testing.T) {
	for _, ip := range []string{
		"10.0.0.1", "10.255.255.254",
		"172.16.0.1", "172.17.0.1", "172.31.255.255", // RFC1918 172.16/12
		"192.168.0.1", "192.168.255.254",
		"127.0.0.1", "127.1.2.3",
		"169.254.1.1", "169.254.169.254", // 云元数据端点
		"100.64.0.1", "100.127.255.254", // CGNAT /8..: 100.64/10
		"0.0.0.0", "0.1.2.3",
	} {
		if !IsLocalInventoryIP(ip) {
			t.Errorf("%s 应判为不可入库地址", ip)
		}
	}
}

func TestIsLocalInventoryIP_PublicAddresses(t *testing.T) {
	for _, ip := range []string{
		"8.8.8.8", "1.1.1.1", "199.116.114.11",
		"172.15.255.255", // 172.16/12 的**下方**边界外，是公网
		"172.32.0.1",     // 172.16/12 的**上方**边界外，是公网
		"100.63.255.255", // CGNAT 下方边界外
		"100.128.0.1",    // CGNAT 上方边界外
		"192.169.0.1",    // 192.168/16 之外
		"11.0.0.1",       // 10/8 之外
	} {
		if IsLocalInventoryIP(ip) {
			t.Errorf("%s 是公网地址，不应被判为本地库存", ip)
		}
	}
}

func TestIsLocalInventoryIP_RejectsMalformed(t *testing.T) {
	for _, s := range []string{"", "abc", "1.2.3", "1.2.3.4.5", "256.1.1.1", "1.2.3.4 "} {
		if IsLocalInventoryIP(s) {
			t.Errorf("%q 不是合法 IPv4，不应判为本地库存", s)
		}
	}
}
