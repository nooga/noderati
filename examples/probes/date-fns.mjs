// Real date-fns@4: formatting, parsing, arithmetic, intervals and
// relative distance, all on fixed UTC-anchored dates (TZ=UTC is set by the
// probe itself) so the output is deterministic (compatboard probe).
process.env.TZ = "UTC";
const d = await import("date-fns");

const base = new Date(Date.UTC(2024, 1, 28, 13, 45, 30));
console.log(d.format(base, "yyyy-MM-dd HH:mm:ss EEEE do MMMM QQQ"));
console.log(d.formatISO(d.addDays(base, 2)));
console.log(d.format(d.addMonths(base, 12), "PPpp"));
console.log(d.differenceInCalendarDays(new Date(Date.UTC(2025, 0, 1)), base));
console.log(d.isLeapYear(base), d.getDaysInMonth(base), d.getISOWeek(base));
console.log(d.formatDistance(base, d.subHours(base, 49)), "|", d.formatDistanceStrict(base, d.addMinutes(base, 90)));
console.log(JSON.stringify(d.eachDayOfInterval({ start: base, end: d.addDays(base, 3) }).map((x) => d.format(x, "MM/dd"))));
const parsed = d.parse("31/12/2023 23:59", "dd/MM/yyyy HH:mm", new Date(0));
console.log(d.isValid(parsed), d.format(parsed, "yyyy-MM-dd'T'HH:mm"));
console.log(d.isValid(d.parse("31/02/2023", "dd/MM/yyyy", new Date(0))));
console.log(d.format(d.startOfWeek(base, { weekStartsOn: 1 }), "yyyy-MM-dd"), d.format(d.endOfQuarter(base), "yyyy-MM-dd"));
console.log(JSON.stringify(d.intervalToDuration({ start: base, end: new Date(Date.UTC(2026, 5, 1, 0, 0, 0)) })));
