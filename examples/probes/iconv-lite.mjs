// Real iconv-lite@0.4 (body-parser's decoder): single- and double-byte
// encodings, BOM handling, streaming decode/encode and unknown encodings
// (compatboard probe).
import iconv from "iconv-lite";

const hex = (b) => Buffer.from(b).toString("hex");
const text = "héllo wörld € ñ";
for (const enc of ["utf8", "utf16le", "utf16be", "latin1", "win1252", "iso-8859-15", "ascii", "cp437", "koi8-r"]) {
  const buf = iconv.encode(text, enc);
  console.log(enc, buf.length, hex(buf), JSON.stringify(iconv.decode(buf, enc)));
}
const cjk = "日本語テキスト";
for (const enc of ["shift_jis", "euc-jp", "gbk", "big5", "euc-kr"]) {
  const buf = iconv.encode(cjk + "中文한글", enc);
  console.log(enc, hex(buf), iconv.decode(buf, enc));
}
console.log(hex(iconv.encode("a", "utf8", { addBOM: true })), JSON.stringify(iconv.decode(Buffer.from("efbbbf61", "hex"), "utf8")));
console.log(JSON.stringify(iconv.decode(Buffer.from("fffe6100", "hex"), "utf16")), iconv.decode(Buffer.from([0xff, 0xfe, 0x61, 0x00]), "utf8", { stripBOM: false }).length);
console.log(iconv.encodingExists("utf-8"), iconv.encodingExists("klingon"));
try {
  iconv.encode("x", "klingon");
} catch (e) {
  console.log(e.message);
}

const dec = iconv.getDecoder("utf8");
const parts = [Buffer.from([0xe2, 0x82]), Buffer.from([0xac, 0x41])];
console.log(JSON.stringify(parts.map((p) => dec.write(p)).join("") + (dec.end() || "")));
const enc = iconv.getEncoder("utf16le");
console.log(hex(Buffer.concat([enc.write("ab"), enc.end() || Buffer.alloc(0)])));

const chunks = [];
await new Promise((resolve, reject) => {
  const s = iconv.decodeStream("shift_jis");
  s.on("data", (c) => chunks.push(c)).on("end", resolve).on("error", reject);
  const sj = iconv.encode("ストリーム", "shift_jis");
  s.write(sj.subarray(0, 3));
  s.end(sj.subarray(3));
});
console.log(chunks.join(""));
