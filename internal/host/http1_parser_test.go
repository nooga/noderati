package host

import (
	"fmt"
	"strings"
	"testing"
)

// h1Msg is what a driver collects for one message, the way the JS
// HTTPParser hands it to Node's callbacks.
type h1Msg struct {
	method, url, status, reason string
	version                     string
	headers                     []string
	trailers                    []string
	body                        string
	upgrade, keepAlive          bool
	complete                    bool
}

type h1Run struct {
	msgs    []*h1Msg
	errCode string
	stopped int // bytes consumed when an upgrade stopped parsing, else -1
}

// drive feeds chunks to a parser and runs it as http1_prelude.js does.
// headResult is what the kOnHeadersComplete callback returns.
func drive(typ int, lenient uint32, maxHeader int, headResult int, chunks ...string) h1Run {
	p := newH1Parser()
	p.init(typ, maxHeader, lenient)
	run := h1Run{stopped: -1}
	var cur *h1Msg
	for _, c := range chunks {
		data := []byte(c)
		p.feed(data)
	loop:
		for {
			switch p.next() {
			case h1EvNeedMore:
				break loop
			case h1EvMessageBegin:
				cur = &h1Msg{}
				run.msgs = append(run.msgs, cur)
			case h1EvHeaders:
				pairs := p.takePairs()
				if cur.version != "" {
					cur.trailers = append(cur.trailers, pairs...)
				} else {
					cur.headers = append(cur.headers, pairs...)
				}
			case h1EvHeadersComplete:
				cur.headers = append(cur.headers, p.takePairs()...)
				cur.version = fmt.Sprintf("%d.%d", p.major, p.minor)
				if p.method >= 0 {
					cur.method = h1AllMethods[p.method]
					cur.url = string(p.url)
				} else {
					cur.status = fmt.Sprint(p.status)
					cur.reason = string(p.statusMsg)
				}
				cur.upgrade = p.upgrade
				p.afterHeaders(headResult)
				cur.keepAlive = p.keepAlive
			case h1EvBody:
				cur.body += string(data[p.bodyStart:p.bodyEnd])
			case h1EvMessageComplete:
				cur.complete = true
			case h1EvError:
				run.errCode = p.errCode
				return run
			case h1EvStop:
				run.stopped = p.pos
				return run
			}
		}
	}
	return run
}

func bytewise(s string) []string {
	out := make([]string, len(s))
	for i := range s {
		out[i] = s[i : i+1]
	}
	return out
}

func TestHTTP1ParserRequest(t *testing.T) {
	req := "GET /hello?x=1 HTTP/1.1\r\nHost: example.com\r\nX-Pad:  a b \t\r\n\r\n"
	for _, chunks := range [][]string{{req}, bytewise(req)} {
		r := drive(h1Request, 0, 0, 0, chunks...)
		if r.errCode != "" || len(r.msgs) != 1 {
			t.Fatalf("err %q msgs %d", r.errCode, len(r.msgs))
		}
		m := r.msgs[0]
		if m.method != "GET" || m.url != "/hello?x=1" || m.version != "1.1" || !m.complete || !m.keepAlive {
			t.Fatalf("bad message %+v", m)
		}
		want := []string{"Host", "example.com", "X-Pad", "a b"}
		if strings.Join(m.headers, "|") != strings.Join(want, "|") {
			t.Fatalf("headers %q want %q", m.headers, want)
		}
	}
}

func TestHTTP1ParserContentLengthAndPipelining(t *testing.T) {
	in := "POST /a HTTP/1.1\r\nContent-Length: 5\r\n\r\nhello" +
		"GET /b HTTP/1.1\r\n\r\n" +
		"PUT /c HTTP/1.0\r\nContent-Length: 2\r\n\r\nok"
	for _, chunks := range [][]string{{in}, bytewise(in)} {
		r := drive(h1Request, 0, 0, 0, chunks...)
		if r.errCode != "" || len(r.msgs) != 3 {
			t.Fatalf("err %q msgs %d", r.errCode, len(r.msgs))
		}
		if r.msgs[0].body != "hello" || r.msgs[1].url != "/b" || r.msgs[2].body != "ok" {
			t.Fatalf("bad messages %+v %+v %+v", r.msgs[0], r.msgs[1], r.msgs[2])
		}
		if r.msgs[2].keepAlive {
			t.Fatal("HTTP/1.0 without keep-alive should not keep the connection")
		}
	}
}

func TestHTTP1ParserChunkedWithTrailers(t *testing.T) {
	in := "POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n" +
		"5;ext=1\r\nhello\r\n6\r\n world\r\n0\r\nX-Trailer: yes\r\n\r\n"
	for _, chunks := range [][]string{{in}, bytewise(in)} {
		r := drive(h1Request, 0, 0, 0, chunks...)
		if r.errCode != "" || len(r.msgs) != 1 {
			t.Fatalf("err %q msgs %d", r.errCode, len(r.msgs))
		}
		m := r.msgs[0]
		if m.body != "hello world" || !m.complete {
			t.Fatalf("body %q complete %v", m.body, m.complete)
		}
		if strings.Join(m.trailers, "|") != "X-Trailer|yes" {
			t.Fatalf("trailers %q", m.trailers)
		}
	}
}

func TestHTTP1ParserResponses(t *testing.T) {
	// Body to EOF, no keep-alive.
	r := drive(h1Response, 0, 0, 0, "HTTP/1.1 200 OK\r\nX: y\r\n\r\npart1", "part2")
	m := r.msgs[0]
	if m.status != "200" || m.reason != "OK" || m.body != "part1part2" || m.keepAlive || m.complete {
		t.Fatalf("bad eof response %+v", m)
	}
	p := newH1Parser()
	p.init(h1Response, 0, 0)
	p.feed([]byte("HTTP/1.1 200 OK\r\n\r\nabc"))
	for p.next() != h1EvNeedMore {
		if p.state == sHeadersDone {
			p.afterHeaders(0)
		}
	}
	if complete, code, _ := p.finish(); !complete || code != "" {
		t.Fatalf("finish: complete %v code %q", complete, code)
	}
	// HEAD response: callback returns 1, no body is read.
	r = drive(h1Response, 0, 0, 1, "HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\nHTTP/1.1 204 No Content\r\n\r\n")
	if len(r.msgs) != 2 || r.msgs[0].body != "" || r.msgs[1].status != "204" {
		t.Fatalf("head responses %+v", r.msgs)
	}
	// 1xx then final response.
	r = drive(h1Response, 0, 0, 0, "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\nx")
	if len(r.msgs) != 2 || r.msgs[1].body != "x" {
		t.Fatalf("1xx %+v", r.msgs)
	}
	// Status line without a reason phrase.
	r = drive(h1Response, 0, 0, 0, "HTTP/1.1 404\r\nContent-Length: 0\r\n\r\n")
	if r.errCode != "" || r.msgs[0].status != "404" || r.msgs[0].reason != "" {
		t.Fatalf("no reason %+v %q", r.msgs, r.errCode)
	}
}

func TestHTTP1ParserUpgrade(t *testing.T) {
	in := "GET /ws HTTP/1.1\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\nRAWBYTES"
	r := drive(h1Request, 0, 0, 2, in)
	if r.stopped != len(in)-len("RAWBYTES") || !r.msgs[0].upgrade || !r.msgs[0].complete {
		t.Fatalf("upgrade: stopped %d msg %+v", r.stopped, r.msgs[0])
	}
	r = drive(h1Request, 0, 0, 0, "CONNECT example.com:443 HTTP/1.1\r\n\r\nTLS")
	if r.stopped < 0 || r.msgs[0].url != "example.com:443" {
		t.Fatalf("connect: %+v", r)
	}
}

func TestHTTP1ParserMalformed(t *testing.T) {
	cases := []struct {
		name, in, code string
		lenient        uint32
		max            int
	}{
		{"bad method", "GOT / HTTP/1.1\r\n\r\n", "HPE_INVALID_METHOD", 0, 0},
		{"lowercase method", "get / HTTP/1.1\r\n\r\n", "HPE_INVALID_METHOD", 0, 0},
		{"bad version", "GET / HTTP/1.7\r\n\r\n", "HPE_INVALID_VERSION", 0, 0},
		{"no HTTP", "GET / FTP/1.1\r\n\r\n", "HPE_INVALID_CONSTANT", 0, 0},
		{"CR without LF", "GET / HTTP/1.1\r\nA: b\rC: d\r\n\r\n", "HPE_LF_EXPECTED", 0, 0},
		{"bare LF", "GET / HTTP/1.1\r\nA: b\nC: d\r\n\r\n", "HPE_CR_EXPECTED", 0, 0},
		{"space before colon", "GET / HTTP/1.1\r\nContent-Length : 5\r\n\r\n", "HPE_INVALID_HEADER_TOKEN", 0, 0},
		{"obs-fold", "GET / HTTP/1.1\r\nA: b\r\n c\r\n\r\n", "HPE_INVALID_HEADER_TOKEN", 0, 0},
		{"value control char", "GET / HTTP/1.1\r\nA: b\x01\r\n\r\n", "HPE_INVALID_HEADER_TOKEN", 0, 0},
		{"duplicate CL", "POST / HTTP/1.1\r\nContent-Length: 1\r\nContent-Length: 1\r\n\r\nx", "HPE_UNEXPECTED_CONTENT_LENGTH", 0, 0},
		{"CL then TE", "POST / HTTP/1.1\r\nContent-Length: 1\r\nTransfer-Encoding: chunked\r\n\r\n", "HPE_INVALID_TRANSFER_ENCODING", 0, 0},
		{"TE then CL", "POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\nContent-Length: 1\r\n\r\n", "HPE_UNEXPECTED_CONTENT_LENGTH", 0, 0},
		{"TE not chunked", "POST / HTTP/1.1\r\nTransfer-Encoding: chunkedchunked\r\n\r\n", "HPE_INVALID_TRANSFER_ENCODING", 0, 0},
		{"chunked twice", "POST / HTTP/1.1\r\nTransfer-Encoding: chunked, chunked\r\n\r\n", "HPE_INVALID_TRANSFER_ENCODING", 0, 0},
		{"bad CL", "POST / HTTP/1.1\r\nContent-Length: 1x\r\n\r\n", "HPE_INVALID_CONTENT_LENGTH", 0, 0},
		{"bad chunk size", "POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\nzz\r\n", "HPE_INVALID_CHUNK_SIZE", 0, 0},
		{"chunk size CR CR", "POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n5\r\r;ABCD\r\n", "HPE_LF_EXPECTED", 0, 0},
		{"header overflow", "GET / HTTP/1.1\r\nA: " + strings.Repeat("x", 100) + "\r\n\r\n", "HPE_HEADER_OVERFLOW", 0, 64},
		{"chunk extensions overflow", "POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n1;" + strings.Repeat("a", 20000) + "\r\n", "HPE_CHUNK_EXTENSIONS_OVERFLOW", 0, 0},
		{"data after close", "GET / HTTP/1.1\r\nConnection: close\r\n\r\nGET / HTTP/1.1\r\n\r\n", "HPE_CLOSED_CONNECTION", 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, chunks := range [][]string{{c.in}, bytewise(c.in)} {
				r := drive(h1Request, c.lenient, c.max, 0, chunks...)
				if r.errCode != c.code {
					t.Fatalf("got %q want %q", r.errCode, c.code)
				}
			}
		})
	}
}

func TestHTTP1ParserLenient(t *testing.T) {
	r := drive(h1Request, h1LenientAll, 0, 0, "GET / HTTP/1.1\r\nA: b\x01\r\nContent-Length: 1\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n")
	if r.errCode != "" || !r.msgs[0].complete {
		t.Fatalf("lenient: %q %+v", r.errCode, r.msgs)
	}
	r = drive(h1Request, 0, 0, 0, "\r\n\r\nGET / HTTP/1.1\r\n\r\n")
	if r.errCode != "" || len(r.msgs) != 1 {
		t.Fatalf("leading empty lines: %q %+v", r.errCode, r.msgs)
	}
}

func TestHTTP1ParserHeaderBatches(t *testing.T) {
	var b strings.Builder
	b.WriteString("GET / HTTP/1.1\r\n")
	for i := 0; i < 70; i++ {
		fmt.Fprintf(&b, "H%d: v%d\r\n", i, i)
	}
	b.WriteString("\r\n")
	p := newH1Parser()
	p.init(h1Request, 0, 0)
	p.feed([]byte(b.String()))
	batches, total := 0, 0
	for {
		ev := p.next()
		if ev == h1EvNeedMore {
			break
		}
		switch ev {
		case h1EvHeaders:
			batches++
			total += len(p.takePairs()) / 2
		case h1EvHeadersComplete:
			if !p.flushed {
				t.Fatal("expected flushed head")
			}
			total += len(p.takePairs()) / 2
			p.afterHeaders(0)
		}
	}
	if batches != 2 || total != 70 {
		t.Fatalf("batches %d total %d", batches, total)
	}
}
