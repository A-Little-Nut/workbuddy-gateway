// Daily activity report: one event per account lights up the growth streak and
// unlocks the first_buddy task (the prerequisite for cat travel).
//
// Host global: activity() -> {ok, message?}. The event body is built in Go so
// that its shape cannot drift from what the client sends.

function run(ctx) {
  var res = activity();
  if (!res.ok) {
    return { task: "activity", uid: ctx.account.uid, ok: false, message: res.message };
  }
  log("activity reported uid=" + ctx.account.uid);
  return { task: "activity", uid: ctx.account.uid, ok: true };
}
