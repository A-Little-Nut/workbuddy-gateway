// Daily check-in for one account.
//
// The host calls run(ctx) with:
//   ctx.account  {uid, realm, access_token, base_url}
//   ctx.input    free-form object from the scheduler
// Host globals: http({method,url,body,headers}), log(...), sleep(ms).
//
// Returns {ok: bool, credits: number|null, message: string}. The scheduler
// records the result and, when credits come back, feeds them to the pool.

function run(ctx) {
  var account = ctx.account;
  var res = http({
    method: "POST",
    url: account.base_url + "/v2/plugin/checkin",
    headers: {
      "Authorization": "Bearer " + account.access_token,
      "Content-Type": "application/json"
    },
    body: "{}"
  });

  if (res.status === 401) {
    return { ok: false, credits: null, message: "token rejected" };
  }
  if (res.status !== 200) {
    return { ok: false, credits: null, message: "status " + res.status };
  }

  var body = JSON.parse(res.body);
  var credits = body && body.data && body.data.credits;
  log("check-in ok for " + account.uid);
  return {
    ok: true,
    credits: typeof credits === "number" ? credits : null,
    message: "checked in"
  };
}
