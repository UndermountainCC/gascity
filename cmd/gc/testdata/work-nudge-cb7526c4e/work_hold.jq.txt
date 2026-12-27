# Whether a ready bead is held: the one definition, read by work_nudge.sh
# before it asks for a work nudge and by gc before it delivers a queued work
# notice.

# The epoch seconds of a UTC timestamp, null for anything else.
def utc_epoch:
    if type == "string" and test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.][0-9]+)?(Z|[+]00:00)$")
    then (.[0:19] + "Z") | (try fromdateiso8601 catch null)
    else null end;

# "free", "held" or "badhold" for a row gc ready lists: held by one of the
# $holds labels or by a hold.until metadata time still to come, badhold when
# hold.until is not a UTC timestamp.
def work_hold($holds):
    (.metadata // {}) as $m
    | $m["hold.until"] as $raw
    | (if $raw == null or $raw == "" then "free"
       else ($raw | utc_epoch) as $until
            | if $until == null then "badhold" elif $until > now then "held" else "free" end
       end) as $timed
    | if $timed == "free" and ((.labels // []) | any(.[]; . as $l | any($holds[]; . == $l)))
      then "held" else $timed end;
