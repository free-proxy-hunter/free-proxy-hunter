// SOCKS4 userid 的现场 A/B：同一批真实代理，用「旧实现（空 userid）」与
// 「新实现（非空占位 userid）」各握手一次，看成功率差多少。
//
// 只做一次 TCP 拨号 + SOCKS4 CONNECT 到 ip-api:80，不转发任何业务请求。
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	targetHost = "208.95.112.1"
	targetPort = 80
	timeout    = 5 * time.Second
)

func buildReq(port int, userid string, domain string) []byte {
	req := []byte{0x04, 0x01, byte(port >> 8), byte(port & 0xff)}
	if ip := net.ParseIP(targetHost).To4(); ip != nil {
		req = append(req, ip...)
	} else {
		req = append(req, 0x00, 0x00, 0x00, 0x01)
	}
	req = append(req, []byte(userid)...)
	req = append(req, 0x00)
	if domain != "" {
		req = append(req, []byte(domain)...)
		req = append(req, 0x00)
	}
	return req
}

// try 返回 (成功?, 失败原因)
func try(addr, userid string) (bool, string) {
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return false, "dial:" + firstLine(err.Error())
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := conn.Write(buildReq(targetPort, userid, "")); err != nil {
		return false, "write:" + firstLine(err.Error())
	}
	resp := make([]byte, 8)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return false, "read:" + firstLine(err.Error())
	}
	if resp[0] != 0x00 {
		return false, fmt.Sprintf("badver:%d", resp[0])
	}
	if resp[1] != 0x5a {
		return false, fmt.Sprintf("reject:%d", resp[1])
	}
	// 顺手证明确实能转发：发一个极小请求，看有没有 HTTP 响应回来。
	req := "GET /json/abc HTTP/1.1\r\nHost: ip-api.com\r\nConnection: close\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		return true, "handshake-ok-forward-write-fail"
	}
	br := bufio.NewReader(conn)
	line, _ := br.ReadString('\n')
	if strings.HasPrefix(line, "HTTP/") {
		return true, "ok-with-forward"
	}
	return true, "handshake-ok-no-response"
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 60 {
		s = s[:60]
	}
	return strings.ReplaceAll(s, "\t", " ")
}

type outcome struct {
	addr   string
	oldOK  bool
	oldWhy string
	newOK  bool
	newWhy string
}

func main() {
	addrs := []string{}
	dec := json.NewDecoder(os.Stdin)
	if err := dec.Decode(&addrs); err != nil {
		fmt.Fprintln(os.Stderr, "读地址失败:", err)
		os.Exit(2)
	}
	fmt.Printf("样本 socks4 代理：%d 条\n", len(addrs))

	var mu sync.Mutex
	res := make([]outcome, 0, len(addrs))
	sem := make(chan struct{}, 30)
	var wg sync.WaitGroup
	for _, a := range addrs {
		a := a
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			o := outcome{addr: a}
			o.oldOK, o.oldWhy = try(a, "")  // 旧：空 userid
			o.newOK, o.newWhy = try(a, "u") // 新：非空占位 userid
			mu.Lock()
			res = append(res, o)
			mu.Unlock()
		}()
	}
	wg.Wait()

	var oldN, newN, both, onlyNew, onlyOld int
	reasons := map[string]int{}
	for _, o := range res {
		if o.oldOK {
			oldN++
		}
		if o.newOK {
			newN++
		}
		switch {
		case o.oldOK && o.newOK:
			both++
		case !o.oldOK && o.newOK:
			onlyNew++
			reasons[o.oldWhy]++
		case o.oldOK && !o.newOK:
			onlyOld++
			reasons["新失败:"+o.newWhy]++
		}
	}
	fmt.Printf("\n旧(空userid) 握手成功: %d/%d = %.1f%%\n", oldN, len(res), pct(oldN, len(res)))
	fmt.Printf("新(占位userid) 握手成功: %d/%d = %.1f%%\n", newN, len(res), pct(newN, len(res)))
	fmt.Printf("两边都成功: %d ｜ 只有新成功: %d ｜ 只有旧成功: %d\n", both, onlyNew, onlyOld)
	if onlyNew > 0 || onlyOld > 0 {
		fmt.Println("\n差异样本的旧实现失败原因（前 12 类）：")
		type kv struct {
			k string
			v int
		}
		var list []kv
		for k, v := range reasons {
			list = append(list, kv{k, v})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].v > list[j].v })
		for i, e := range list {
			if i >= 12 {
				break
			}
			fmt.Printf("  %-40s %d\n", e.k, e.v)
		}
	}
	// 落一份逐条明细，便于复核
	f, _ := os.Create("/tmp/socks4ab-detail.tsv")
	if f != nil {
		defer f.Close()
		fmt.Fprintln(f, "addr\told\tnew\told_why\tnew_why")
		for _, o := range res {
			fmt.Fprintf(f, "%s\t%v\t%v\t%s\t%s\n", o.addr, o.oldOK, o.newOK, o.oldWhy, o.newWhy)
		}
	}
	fmt.Println("\n逐条明细: /tmp/socks4ab-detail.tsv")
	_ = strconv.Itoa
}

func pct(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) * 100 / float64(b)
}
