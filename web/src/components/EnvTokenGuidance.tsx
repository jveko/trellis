export function EnvTokenSetup({ short = false }: { short?: boolean }) {
  return (
    <>
      Set <code>TRELLIS_ADMIN_TOKEN</code> to a token (<code>tok-</code> plus 43 base64url
      characters = 32 random bytes), or mount a token file and set{" "}
      <code>TRELLIS_ADMIN_TOKEN_FILE</code>, for example{" "}
      <code>/run/secrets/trellis_admin_token</code>, then restart the server and unlock with that
      token.
      {short ? null : " Once an admin token exists, create and manage tokens in the console."}
    </>
  );
}
