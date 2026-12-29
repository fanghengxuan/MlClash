package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const evaluationProbeTimeout = 6 * time.Second

var errEvaluationAttribution = errors.New("无法确认节点连接归因")

type evaluationProbeResponse struct {
	status uint16
	tls    evaluationStage
	https  evaluationStage
	ttfb   uint32
	total  uint32
	body   []byte
	bytes  int64
}

func evaluationChain(snapshot *ConnSnapshot, source *net.TCPAddr, inbound, target, node string) bool {
	matches := 0
	isNode := false
	for _, connection := range snapshot.Connections {
		m := connection.Metadata
		if m.SourceIP != source.IP.String() || m.SourcePort != itoa(source.Port) || m.InboundPort != inbound ||
			m.DestPort != "443" || (!strings.EqualFold(m.Host, target) && m.DestIP != target) {
			continue
		}
		matches++
		groupOK, nodeOK := false, false
		for _, member := range connection.Chains {
			groupOK = groupOK || member == groupQuality
			nodeOK = nodeOK || member == node
		}
		isNode = connection.ID != "" && groupOK && nodeOK
	}
	return matches == 1 && isNode
}

func (a *App) evaluationProbe(ctx context.Context, ticket engineTicket, port int, node string, target *url.URL, connectHost string, limit int64) (evaluationProbeResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, evaluationProbeTimeout)
	defer cancel()
	start := time.Now()
	if !a.engine.ready(ticket) {
		return evaluationProbeResponse{}, errEvaluationAttribution
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", net.JoinHostPort("127.0.0.1", itoa(port)))
	if err != nil {
		return evaluationProbeResponse{}, errEvaluationAttribution
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	dest := net.JoinHostPort(connectHost, "443")
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", dest, dest); err != nil {
		return evaluationProbeResponse{}, errEvaluationAttribution
	}
	response, err := http.ReadResponse(bufio.NewReaderSize(io.LimitReader(conn, 16<<10), 4096), &http.Request{Method: http.MethodConnect})
	if err != nil || response.StatusCode != http.StatusOK {
		return evaluationProbeResponse{}, errEvaluationAttribution
	}
	secure := tls.Client(conn, &tls.Config{ServerName: target.Hostname(), MinVersion: tls.VersionTLS12})
	tlsErr := secure.HandshakeContext(ctx)
	source := conn.LocalAddr().(*net.TCPAddr)
	snapshot, err := a.clash.connectionsContext(ctx)
	if err != nil || !evaluationChain(snapshot, source, itoa(port), connectHost, node) || !a.engine.ready(ticket) {
		return evaluationProbeResponse{}, errEvaluationAttribution
	}
	if tlsErr != nil {
		return evaluationProbeResponse{tls: evaluationFailed, https: evaluationFailed}, tlsErr
	}
	result := evaluationProbeResponse{tls: evaluationSucceeded, https: evaluationFailed}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return result, err
	}
	request.Close = true
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("User-Agent", "MlClash/"+panelVersion)
	if err := request.Write(secure); err != nil {
		return result, err
	}
	wrote := time.Now()
	reader := bufio.NewReaderSize(io.LimitReader(secure, 16<<10+max(limit, -limit)), 4096)
	if _, err := reader.Peek(1); err != nil {
		return result, err
	}
	first := time.Now()
	response, err = http.ReadResponse(reader, request)
	if err != nil {
		return result, err
	}
	defer func() { conn.Close(); response.Body.Close() }()
	result.status, result.https = uint16(response.StatusCode), evaluationSucceeded
	result.ttfb, result.total = uint32(first.Sub(wrote).Milliseconds()), uint32(first.Sub(start).Milliseconds())
	if limit < 0 {
		limit = -limit
		if response.ContentLength > limit || response.Header.Get("Content-Encoding") != "" {
			return result, errors.New("测速响应超过限制或使用压缩")
		}
		result.bytes, err = io.Copy(io.Discard, io.LimitReader(response.Body, limit))
		result.total = uint32(time.Since(start).Milliseconds())
		if err != nil {
			return result, err
		}
	} else if limit > 0 {
		if response.ContentLength > limit || response.Header.Get("Content-Encoding") != "" {
			return result, errors.New("探测响应超过限制或使用压缩")
		}
		result.body, err = io.ReadAll(io.LimitReader(response.Body, limit+1))
		if err != nil || int64(len(result.body)) > limit {
			return result, errors.New("探测响应超过限制或读取失败")
		}
	}
	if !a.engine.ready(ticket) {
		return evaluationProbeResponse{}, errEvaluationAttribution
	}
	return result, nil
}

var evaluationNonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
}

func evaluationPublicAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLinkLocalUnicast() {
		return false
	}
	for _, prefix := range evaluationNonPublic {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func parseEvaluationDNS(body []byte) (string, bool) {
	var answer struct {
		Status *int
		Answer []struct {
			Type int
			Data string
		}
	}
	if json.Unmarshal(body, &answer) != nil || answer.Status == nil || *answer.Status != 0 {
		return "", false
	}
	addr := ""
	for _, item := range answer.Answer {
		if item.Type != 1 {
			continue
		}
		ip, err := netip.ParseAddr(item.Data)
		if err != nil || !ip.Is4() || !evaluationPublicAddress(ip) {
			return "", false
		}
		if addr == "" {
			addr = ip.String()
		}
	}
	return addr, addr != ""
}
