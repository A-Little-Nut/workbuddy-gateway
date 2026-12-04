// Daily check-in.
//
// Host globals: checkin(), credits(), refresh(), log(...), sleep(ms).
// checkin() hits the upstream, treats "already checked in" as success and
// refreshes the pool's credit figure. Returns {ok, already} or {ok:false}.

function run(ctx) {
  var res = checkin();
  if (!res.ok) {
    return { task: "checkin", uid: ctx.account.uid, ok: false, message: res.message };
  }
  log("check-in ok uid=" + ctx.account.uid + " already=" + res.already);
  return { task: "checkin", uid: ctx.account.uid, ok: true, already: res.already };
}
