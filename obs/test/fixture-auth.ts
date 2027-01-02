const keyPair = await crypto.subtle.generateKey(
  {
    name: "RSASSA-PKCS1-v1_5",
    modulusLength: 2048,
    publicExponent: new Uint8Array([1, 0, 1]),
    hash: "SHA-256",
  },
  true,
  ["sign", "verify"],
);
const publicJwk = await crypto.subtle.exportKey("jwk", keyPair.publicKey);
Object.assign(publicJwk, { alg: "RS256", kid: "obs-dev-1", use: "sig" });
export const fixtureJwks = { keys: [publicJwk] };
export const fixtureEnv = {
  OBS_AUTH_MODE: "fixture-jwt",
  ENVIRONMENT: "development",
  OBS_FIXTURE_JWKS: JSON.stringify(fixtureJwks),
};

function base64Url(value: unknown): string {
  return Buffer.from(typeof value === "string" ? value : JSON.stringify(value)).toString(
    "base64url",
  );
}

export async function signedAssertion(
  claimOverrides: Record<string, unknown> = {},
  headerOverrides: Record<string, unknown> = {},
): Promise<string> {
  const now = Math.floor(Date.now() / 1000);
  const encodedHeader = base64Url({
    alg: "RS256",
    kid: "obs-dev-1",
    typ: "JWT",
    ...headerOverrides,
  });
  const encodedClaims = base64Url({
    iss: "https://obs.test.invalid",
    aud: ["obs-dev"],
    sub: "fixture-cli",
    iat: now,
    nbf: now - 1,
    exp: now + 300,
    ...claimOverrides,
  });
  const signed = new TextEncoder().encode(`${encodedHeader}.${encodedClaims}`);
  const signature = await crypto.subtle.sign(
    "RSASSA-PKCS1-v1_5",
    keyPair.privateKey,
    signed,
  );
  return `${encodedHeader}.${encodedClaims}.${Buffer.from(signature).toString("base64url")}`;
}
