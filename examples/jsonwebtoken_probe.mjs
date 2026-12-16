import jwt from "jsonwebtoken";

const secret = "test-secret-do-not-use-in-prod";

// HS256 sign + verify
// A fixed iat (and a matching verify clock) keeps the token, and so this
// probe's stdout, identical from run to run.
const IAT = 1700000000;
const clock = { clockTimestamp: IAT + 60 };
const token = jwt.sign({ userId: 42, role: "admin", iat: IAT }, secret, {
  expiresIn: "1h",
  issuer: "noderati-test",
});
console.log("token:", token);

const decoded = jwt.verify(token, secret, clock);
console.log("decoded:", JSON.stringify(decoded));

// decode without verifying
const decodedOnly = jwt.decode(token, { complete: true });
console.log("header:", JSON.stringify(decodedOnly.header));

// expired token should throw TokenExpiredError
try {
  const expired = jwt.sign({ foo: "bar", iat: IAT }, secret, { expiresIn: -10 });
  jwt.verify(expired, secret, clock);
  console.log("ERROR: expected expired token to throw");
} catch (e) {
  console.log("expired token correctly threw:", e.name, e.message);
}

// wrong secret should throw JsonWebTokenError
try {
  jwt.verify(token, "wrong-secret", clock);
  console.log("ERROR: expected bad signature to throw");
} catch (e) {
  console.log("bad signature correctly threw:", e.name, e.message);
}

// RS256 with a freshly generated key pair: the token differs per run, so
// only the verification results are printed.
const { generateKeyPairSync } = await import("crypto");
const { privateKey, publicKey } = generateKeyPairSync("rsa", { modulusLength: 2048 });
const rsToken = jwt.sign({ sub: "rs" , iat: IAT }, privateKey, { algorithm: "RS256" });
console.log("RS256 header:", JSON.stringify(jwt.decode(rsToken, { complete: true }).header));
console.log("RS256 verify:", JSON.stringify(jwt.verify(rsToken, publicKey, { algorithms: ["RS256"], ...clock })));
try {
  jwt.verify(rsToken, secret, { algorithms: ["HS256"], ...clock });
  console.log("ERROR: expected algorithm mismatch to throw");
} catch (e) {
  console.log("algorithm mismatch correctly threw:", e.name, e.message);
}

console.log("ALL OK");
