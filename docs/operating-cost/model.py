"""ParkingFinder 營運預算。金額在輸出時才取整，計算本身不需要第三方套件。"""
import json
from dataclasses import dataclass
from datetime import date
from decimal import Decimal, InvalidOperation, ROUND_CEILING, ROUND_HALF_UP
from pathlib import Path
from string import Formatter


GIB = Decimal(1024**3)
LAYERS = {"bay", "segment", "lot"}
USAGE_FIELDS = {
    "map_reads_per_mau", "map_response_bytes", "trips_per_mau", "occupied_fraction",
    "accept_fraction_of_occupied", "second_notice_fraction_of_occupied", "open_fraction_of_notices",
    "push_retry_fraction", "registration_calls_per_mau", "controls_per_trip", "controls_per_open",
    "controls_per_accept", "extra_map_reads_per_open", "control_response_bytes", "push_wire_bytes",
    "registered_devices_per_mau", "device_bytes", "watch_bytes", "event_bytes", "log_bytes_per_request",
    "log_days", "trip_days", "snapshot_days",
}
PLATFORM_FIELDS = {"apple_annual_twd", "google_play_onetime_usd", "push_twd_per_send"}


def check_keys(section, values, required):
    if not isinstance(values, dict):
        raise ValueError(f"{section} 須為一組具名設定值")
    missing = sorted(required - values.keys())
    extra = sorted(values.keys() - required)
    if missing or extra:
        errors = []
        if missing:
            errors.append("缺少 " + ", ".join(missing))
        if extra:
            errors.append("未知 " + ", ".join(extra))
        raise ValueError(f"{section} 欄位有誤（{' / '.join(errors)}）")


def number(value, field, *, positive=False, integer=False, fraction=False):
    try:
        result = Decimal(str(value))
    except (ValueError, InvalidOperation) as exc:
        raise ValueError(f"{field} 須填數字") from exc
    if not result.is_finite() or result < 0 or (positive and result == 0):
        raise ValueError(f"{field} 的數值超出範圍")
    if integer and result != result.to_integral_value():
        raise ValueError(f"{field} 須為整數")
    if fraction and result > 1:
        raise ValueError(f"{field} 的比例須介於 0 與 1")
    return result


def fmt(value, places=0):
    quantum = Decimal(1).scaleb(-places)
    rounded = Decimal(str(value)).quantize(quantum, rounding=ROUND_HALF_UP)
    return f"{rounded:,.{places}f}"


def ceil(value):
    return value.to_integral_value(rounding=ROUND_CEILING)


def load(path):
    with Path(path).open(encoding="utf-8") as stream:
        return Budget(json.load(stream, parse_float=Decimal))


@dataclass(frozen=True)
class Scope:
    name: str
    feeds: int
    city_count: int
    eligible: Decimal
    requests: Decimal
    points: tuple
    allowances: tuple
    prices: tuple
    plan: str


class Budget:
    def __init__(self, cfg):
        self.config = cfg
        try:
            self._prepare()
        except (TypeError, KeyError, AttributeError) as exc:
            raise ValueError(f"請核對 inputs.json 欄位名稱與結構（{exc}）") from exc

    def _prepare(self):
        cfg = self.config
        if cfg["schema_version"] != 1:
            raise ValueError("僅支援 schema_version 1")
        self.days = number(cfg["basis"]["month_days"], "month_days", positive=True)
        self.fx = number(cfg["basis"]["twd_per_usd"], "twd_per_usd", positive=True)
        check_keys("usage", cfg["usage"], USAGE_FIELDS)
        check_keys("platform", cfg["platform"], PLATFORM_FIELDS)
        self.usage = {k: number(v, k, fraction=k.endswith("_fraction") or "_fraction_of_" in k)
                      for k, v in cfg["usage"].items()}
        self.platform = {k: number(v, k) for k, v in cfg["platform"].items()}
        aws = cfg["aws"]
        self.aws = {k: number(aws[k], k, positive=(k == "disk_growth_gib"))
                    for k in ("ipv4_usd_hour", "gp3_usd_gib_month", "snapshot_usd_gib_month",
                              "disk_growth_gib", "free_egress_gib")}
        self.hosts = {}
        for code, h in aws["hosts"].items():
            self.hosts[code] = {k: number(h[k], k, positive=(k == "base_disk_gib"))
                                for k in ("usd_hour", "base_disk_gib", "base_snapshot_gib", "spare_disk_gib")}
            if not h["name"] or self.hosts[code]["spare_disk_gib"] > self.hosts[code]["base_disk_gib"]:
                raise ValueError(f"請核對主機 {code} 的名稱與預留空間")
        self.egress_tiers = []
        previous = 0
        for tier in aws["egress_tiers"]:
            end = number(tier["through_billable_gib"], "through_billable_gib", positive=True)
            if end <= previous:
                raise ValueError("外傳級距需依累計用量遞增")
            self.egress_tiers.append((end, number(tier["usd_per_gib"], "usd_per_gib")))
            previous = end
        if not self.egress_tiers:
            raise ValueError("請至少設定一個外傳級距")
        tdx = cfg["tdx"]
        self.tdx = {k: number(tdx[k], k, positive=(k != "reserve_fraction"))
                    for k in ("poll_minutes", "requests_per_feed_poll", "requests_per_point",
                              "mb_per_point", "reserve_fraction")}
        self.poll_mb = [number(v, "mb_per_feed_poll") for v in tdx["mb_per_feed_poll"]]
        if len(self.poll_mb) != 3 or self.poll_mb != sorted(self.poll_mb):
            raise ValueError("mb_per_feed_poll 依序填入低、中、高三檔資料量")
        self.plan_tiers = []
        last_point = -1
        for p in tdx["plans"]:
            first = number(p["min_points"], "min_points", integer=True)
            last = number(p["max_points"], "max_points", integer=True)
            step = number(p["step_points"], "step_points", integer=True, positive=True)
            if first <= last_point or last < first or (last - first) % step:
                raise ValueError(f"請核對 TDX {p['name']} 方案的上下限與步進")
            initial_fee = number(p["min_monthly_twd"], "min_monthly_twd")
            step_fee = number(p["step_twd"], "step_twd")
            per_minute = (number(p["rate_requests"], "rate_requests", positive=True) * 60 /
                          number(p["rate_seconds"], "rate_seconds", positive=True))
            for pts in range(int(first), int(last + 1), int(step)):
                fee = initial_fee + (pts - first) / step * step_fee
                self.plan_tiers.append((pts, fee, p["name"], per_minute))
            last_point = last
        coverage = {}
        for group in cfg["coverage"]:
            layers = group["layers"]
            if not isinstance(layers, list) or set(layers) - LAYERS or len(layers) != len(set(layers)):
                raise ValueError("coverage 中有未知或重複的資料層")
            if not isinstance(group["cities"], list):
                raise ValueError("coverage.cities 須為城市清單")
            for city in group["cities"]:
                if not isinstance(city, str) or not city or city in coverage:
                    raise ValueError(f"coverage 的縣市重複或無效：{city}")
                coverage[city] = set(layers)
        self.scopes = {key: self._scope(raw, coverage) for key, raw in cfg["scopes"].items()}
        if not isinstance(cfg["scenarios"], list) or not cfg["scenarios"]:
            raise ValueError("請至少設定一個營運情境")
        self.scenarios = cfg["scenarios"]
        seen = set()
        for sc in self.scenarios:
            if sc["scope"] not in self.scopes or sc["host"] not in self.hosts:
                raise ValueError(f"情境的範圍或機型未定義：{sc}")
            number(sc["mau"], "mau", integer=True)
            signature = (sc["scope"], sc["mau"], sc["host"])
            if signature in seen:
                raise ValueError(f"重複的營運情境：{sc}")
            seen.add(signature)
        required_reviews = {"aws", "tdx", "coverage", "platform", "usage"}
        missing = required_reviews - cfg["reviews"].keys()
        if missing:
            raise ValueError("reviews 缺少查核類別：" + ", ".join(sorted(missing)))
        for key, item in cfg["reviews"].items():
            date.fromisoformat(item["verified_on"])
            if type(item["review_days"]) is not int or item["review_days"] < 1:
                raise ValueError(f"reviews.{key}.review_days 請使用正整數天數")
            if not item["name"] or not item["evidence"] or not isinstance(item["sources"], dict):
                raise ValueError(f"reviews.{key} 需要名稱、依據與來源")
            if key != "usage" and not item["sources"]:
                raise ValueError(f"reviews.{key} 缺少來源連結")
            if any(not url.startswith("https://") for url in item["sources"].values()):
                raise ValueError(f"reviews.{key} 來源請填 HTTPS 網址")

    def _scope(self, raw, coverage):
        selected = raw["cities"]
        if selected == "all":
            selected = list(coverage)
        if (not isinstance(selected, list) or set(selected) - coverage.keys()
                or len(selected) != len(set(selected))):
            raise ValueError(f"範圍 {raw['name']} 的縣市未定義或重複")
        layers = raw["layers"]
        if not isinstance(layers, list) or not layers or set(layers) - LAYERS or len(layers) != len(set(layers)):
            raise ValueError(f"範圍 {raw['name']} 的資料層無效")
        feed_counts = [len(coverage[city].intersection(layers)) for city in selected]
        feeds = sum(feed_counts)
        city_count = sum(count > 0 for count in feed_counts)
        if not feeds:
            raise ValueError(f"範圍 {raw['name']} 沒有可用的資料來源")
        if any(key not in (None, "city_count") for _, key, _, _ in Formatter().parse(raw["name"])):
            raise ValueError("範圍名稱只支援 {city_count} 樣板")
        name = raw["name"].format(city_count=city_count)
        polls = self.days * 1440 / self.tdx["poll_minutes"]
        per_minute = feeds * self.tdx["requests_per_feed_poll"] / self.tdx["poll_minutes"]
        requests = polls * feeds * self.tdx["requests_per_feed_poll"]
        points, allowances, prices, plans = [], [], [], []
        for mb in self.poll_mb:
            need = ((requests / self.tdx["requests_per_point"] + polls * feeds * mb / self.tdx["mb_per_point"])
                    * (1 + self.tdx["reserve_fraction"]))
            tier = next((t for t in self.plan_tiers if t[0] >= need and t[3] >= per_minute), None)
            if tier is None:
                raise ValueError(f"{name} 超出已建模的 TDX 點數或頻率級距，需先取得報價")
            allowance, fee, label, _ = tier
            points.append(need)
            allowances.append(allowance)
            prices.append(fee)
            plans.append(label)
        return Scope(name, feeds, city_count, number(raw["eligible_trip_fraction"], "eligible_trip_fraction",
                                                     fraction=True),
                     requests, tuple(points), tuple(allowances), tuple(prices), plans[1])

    def _egress(self, traffic):
        chargeable = max(0, traffic - self.aws["free_egress_gib"])
        total = Decimal(0)
        start = Decimal(0)
        for end, rate in self.egress_tiers:
            total += max(0, min(end, chargeable) - start) * rate
            if chargeable <= end:
                return total * self.fx
            start = end
        raise ValueError("外傳用量超出目前已查證的價格級距，請補充 AWS 費率")

    def calc(self, scenario, reminders, *, trips=None, occupied=None, retention=None, days_snap=None):
        scope = self.scopes[scenario["scope"]]
        mau = number(scenario["mau"], "mau", integer=True)
        host = self.hosts[scenario["host"]]
        u = self.usage
        trips = u["trips_per_mau"] if trips is None else number(trips, "trips")
        occupied = u["occupied_fraction"] if occupied is None else number(occupied, "occupied", fraction=True)
        retention = u["trip_days"] if retention is None else number(retention, "retention")
        days_snap = u["snapshot_days"] if days_snap is None else number(days_snap, "days_snap")

        trips_tracked = mau * trips * scope.eligible if reminders else Decimal(0)
        affected = trips_tracked * occupied
        events = affected * (1 + u["second_notice_fraction_of_occupied"])
        sent = events * (1 + u["push_retry_fraction"])
        opens = events * u["open_fraction_of_notices"]
        accepts = affected * u["accept_fraction_of_occupied"]
        watches = trips_tracked + accepts
        control = ((mau * u["registration_calls_per_mau"] if reminders else 0)
                   + u["controls_per_trip"] * trips_tracked + u["controls_per_open"] * opens
                   + u["controls_per_accept"] * accepts)
        map_reads = mau * u["map_reads_per_mau"] + opens * u["extra_map_reads_per_open"]
        monthly_log_gib = (map_reads + control) * u["log_bytes_per_request"] / GIB
        devices = mau * u["registered_devices_per_mau"] * u["device_bytes"] / GIB if reminders else Decimal(0)
        written = (watches * u["watch_bytes"] + events * u["event_bytes"]) / GIB
        logs = monthly_log_gib * u["log_days"] / self.days
        live = devices + logs + written * retention / self.days
        step = self.aws["disk_growth_gib"]
        disk = host["base_disk_gib"] + step * ceil(max(0, live - host["spare_disk_gib"]) / step)
        snap = (host["base_snapshot_gib"] + monthly_log_gib * (u["log_days"] + days_snap) / self.days
                + devices + written * (retention + days_snap) / self.days)
        traffic = (map_reads * u["map_response_bytes"] + control * u["control_response_bytes"]
                   + sent * u["push_wire_bytes"]) / GIB
        running = (host["usd_hour"] + self.aws["ipv4_usd_hour"]) * self.days * 24 * self.fx
        fees = {"hostip": running, "vol": disk * self.aws["gp3_usd_gib_month"] * self.fx,
                "backup": snap * self.aws["snapshot_usd_gib_month"] * self.fx, "net": self._egress(traffic),
                "push": sent * self.platform["push_twd_per_send"], "tdx": scope.prices[1],
                "apple": self.platform["apple_annual_twd"] / 12}
        total = sum(fees.values())
        return {**fees, "total": total, "annual": total * 12, "T": trips_tracked, "occ": affected,
                "events": events, "sent": sent, "opens": opens, "accepts": accepts, "watches": watches,
                "control": control, "logs": logs, "devices": devices, "written": written, "live": live,
                "disk": disk, "snap": snap, "traffic": traffic, "host": self.config["aws"]["hosts"][scenario["host"]]["name"]}
