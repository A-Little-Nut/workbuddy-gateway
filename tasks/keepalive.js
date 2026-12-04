// Token keep-alive: rotate the access token before it expires.
//
// refresh() performs the upstream refresh and writes the credential file, so the
// pool picks the new token up on its next directory scan.

function run(ctx) {
  var res = refresh();
  if (!res.ok) {
    return { task: "keepalive", uid: ctx.account.uid, ok: false, message: res.message };
  }
  log("keepalive ok uid=" + ctx.account.uid);
  return { task: "keepalive", uid: ctx.account.uid, ok: true };
}
