package host

import "testing"

// Buffer's utf16le/ucs2 are real UTF-16LE (iconv-lite and many parsers rely
// on it), "ascii" writes latin1 and reads 7 bits, and hex/base64 decode
// leniently. Expected output from real Node v26.3.0.
func TestBufferUTF16AndLenientEncodings(t *testing.T) {
	got := runScriptString(t, `
		import { StringDecoder } from "node:string_decoder";
		const h = (b) => b.toString("hex");
		const out = [];
		out.push(h(Buffer.from("héé€😀", "utf16le")), h(Buffer.from("ab", "ucs2")), Buffer.byteLength("a€😀", "utf16le"));
		out.push(Buffer.from([0x68, 0, 0xac, 0x20, 0x3d, 0xd8, 0x00, 0xde, 0x41]).toString("utf16le"));
		const b = Buffer.alloc(6); out.push(b.write("ab", 1, "ucs2"), h(b));
		out.push(h(Buffer.from("héé€", "ascii")), Buffer.from([0x68, 0xe9, 0xac]).toString("ascii"));
		out.push(JSON.stringify([Buffer.from("zz", "hex"), Buffer.from("abz1", "hex"), Buffer.from("a", "hex"), Buffer.from("0aFf", "hex")].map(h)));
		out.push(JSON.stringify([Buffer.from("a$b", "base64"), Buffer.from("YQ==YQ==", "base64"), Buffer.from("_-8", "base64"), Buffer.from("YWJj", "base64")].map(h)));
		const d = new StringDecoder("utf16le");
		const bytes = Buffer.from("a😀b", "utf16le");
		out.push(JSON.stringify([...bytes].map((x) => d.write(Buffer.from([x]))).join("") + d.end()));
		JSON.stringify(out)
	`)
	want := `["6800e900e900ac203dd800de","61006200",8,"h€😀",4,"006100620000","68e9e9ac","hi,","[\"\",\"ab\",\"\",\"0aff\"]","[\"69\",\"61\",\"ffef\",\"616263\"]","\"a😀b\""]`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
