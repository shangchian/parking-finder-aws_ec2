"""Render the operating budget from the same model used by the text report."""

import os
from datetime import date, timedelta
from decimal import Decimal
from pathlib import Path
from xml.sax.saxutils import escape, quoteattr

from reportlab.lib import colors
from reportlab.lib.enums import TA_LEFT, TA_RIGHT
from reportlab.lib.pagesizes import A4, landscape
from reportlab.lib.styles import ParagraphStyle
from reportlab.pdfbase import pdfmetrics
from reportlab.pdfbase.ttfonts import TTFont
from reportlab.platypus import PageBreak, Paragraph, SimpleDocTemplate, Spacer, Table, TableStyle

from model import fmt


GREEN = colors.HexColor("#165E50")
INK = colors.HexColor("#183B36")
MUTED = colors.HexColor("#49605C")
PALE = colors.HexColor("#E3F0EA")
BORDER = colors.HexColor("#CEDDD7")
STRIPE = colors.HexColor("#F5F8F6")
PAPER = landscape(A4)
MARGIN = 36
CONTENT = PAPER[0] - 2 * MARGIN - 12  # Frame includes six points of padding per side.


def register_fonts():
    defaults = Path("/System/Library/Fonts")
    for name, option, weight in [
        ("BudgetText", "PARKINGFINDER_PDF_FONT", "Light"),
        ("BudgetMedium", "PARKINGFINDER_PDF_BOLD_FONT", "Medium"),
    ]:
        path = Path(os.getenv(option) or os.getenv("PARKINGFINDER_PDF_FONT")
                    or defaults / f"STHeiti {weight}.ttc")
        if not path.is_file():
            raise ValueError(f"找不到繁中字型 {path}，請用 {option} 指向支援繁中的 TrueType 字型。")
        pdfmetrics.registerFont(TTFont(name, str(path), subfontIndex=0))


def paragraph(text, size=10.5, *, bold=False, color=INK, right=False, markup=False):
    style = ParagraphStyle(
        "budget", fontName="BudgetMedium" if bold else "BudgetText",
        fontSize=size, leading=size*1.4, wordWrap="CJK", textColor=color,
        alignment=TA_RIGHT if right else TA_LEFT,
    )
    content = text if markup else escape(str(text)).replace("\n", "<br/>")
    return Paragraph(content, style)


def section(story, title, description=None):
    if story:
        story.append(PageBreak())
    story.extend([paragraph(title, 22, bold=True), Spacer(1, 5)])
    if description:
        story.extend([paragraph(description, 11, color=MUTED), Spacer(1, 12)])


def note(story, body):
    story.extend([paragraph(body, color=MUTED), Spacer(1, 6)])


def subtitle(story, title):
    story.extend([Spacer(1, 3), paragraph(title, 13, bold=True, color=GREEN), Spacer(1, 5)])


def grid(story, headers, rows, widths, *, numbers=(), accents=(), groups=(), size=10.6, pad=5):
    """Repeat complete heading bands when a larger scenario list spans pages."""
    values = []
    rules = [
        ("VALIGN", (0, 0), (-1, -1), "MIDDLE"),
        ("LEFTPADDING", (0, 0), (-1, -1), 5),
        ("RIGHTPADDING", (0, 0), (-1, -1), 5),
        ("TOPPADDING", (0, 0), (-1, -1), pad),
        ("BOTTOMPADDING", (0, 0), (-1, -1), pad),
    ]
    if groups:
        group_row = [""] * len(headers)
        for first, last, label in groups:
            group_row[first] = paragraph(label, size, bold=True, color=colors.white)
            if first != last:
                rules.append(("SPAN", (first, 0), (last, 0)))
            if first:
                rules.append(("LINEBEFORE", (first, 0), (first, 0), 0.6, colors.white))
        values.append(group_row)
        rules.append(("BACKGROUND", (0, 0), (-1, 0), GREEN))
    header_row = len(values)
    for i, row in enumerate([headers, *rows]):
        values.append([
            paragraph(entry, size, bold=i == 0 or j in accents,
                      color=GREEN if i == 0 or j in accents else INK, right=j in numbers)
            for j, entry in enumerate(row)
        ])
        index = i + header_row
        if i == 0 or i % 2 == 0:
            rules.append(("BACKGROUND", (0, index), (-1, index), PALE if i == 0 else STRIPE))
        rules.append(("LINEBELOW", (0, index), (-1, index), 0.45, BORDER))
    table = Table(values, colWidths=[CONTENT*w/sum(widths) for w in widths],
                  repeatRows=header_row+1, hAlign="LEFT")
    table.setStyle(TableStyle(rules))
    story.extend([table, Spacer(1, 9)])


def human(value):
    """Keep precise small rates readable without insignificant trailing zeros."""
    number = format(Decimal(str(value)), ",f")
    return number.rstrip("0").rstrip(".") if "." in number else number


def percent(value):
    return human(Decimal(str(value))*100) + "%"


def summary_pages(story, budget, review_messages, change_summary):
    section(story, "ParkingFinder 月度與年度營運預算",
            "依服務範圍與月活躍人數選一列。各欄均為新臺幣，同列的 TDX 訂閱與 Apple 年費分攤已計入總額。")
    if review_messages:
        note(story, "有待複核項目，請參閱報告末頁的查核紀錄。")
    rows, details, volumes = [], [], []
    for sc in budget.scenarios:
        scope = budget.scopes[sc["scope"]]
        base = budget.calc(sc, False)
        trip = budget.calc(sc, True)
        increase = trip["total"] - base["total"]
        rows.append([
            scope.name + "\n" + base["host"], fmt(sc["mau"]), scope.plan, fmt(scope.allowances[1]), fmt(base["tdx"]),
            fmt(base["total"]), fmt(base["annual"]), fmt(trip["total"]), fmt(trip["annual"]),
            "少於 1" if 0 < increase < 1 else fmt(increase),
        ])
        key = f'{scope.name} · {fmt(sc["mau"])}'
        for label, row in [("只看地圖", base), ("地圖＋改道", trip)]:
            details.append([key if row is base else "", label, *[
                fmt(row[k], 2) for k in ("hostip", "vol", "backup", "net", "push", "tdx", "apple", "total")
            ]])
        volumes.append([key, percent(scope.eligible), *[
            fmt(trip[k]) for k in ("T", "occ", "accepts", "events", "opens", "sent")
        ]])
    grid(story, ["服務範圍與主機", "月活躍用戶", "級別", "點數／月", "月費", "每月", "全年", "每月", "全年", "每月差額"],
         rows, [115, 70, 57, 66, 62, 75, 84, 75, 84, 70],
         groups=[(0, 1, "營運情境"), (2, 4, "建議 TDX 訂閱"), (5, 6, "只看地圖"),
                 (7, 8, "地圖＋改道提醒"), (9, 9, "改道增額")],
         numbers=(1, 3, 4, 5, 6, 7, 8, 9), accents=(6, 8), size=11, pad=5)
    subtitle(story, "月預算與年付款")
    annual_fee = Decimal(str(budget.config["platform"]["apple_annual_twd"]))
    note(story, f"Apple Developer Program 每年一次付 NT${fmt(annual_fee)}。每月總額已分攤 "
         f"NT${fmt(annual_fee/12,2)}，全年總額只計一次年費。年成本以相同用量及費率連續營運十二個月估算，最後取整元。")
    note(story, "試算涵蓋雲端主機、公有 IPv4、磁碟、快照、外傳、遠端推播及 TDX 訂閱。"
         "獨立發送主機、商用底圖、跨區備援、稅費與維運人力須另編預算。")
    reviewed = budget.config["reviews"]
    rates = [f'{category} {reviewed[key]["verified_on"]}'
             for key, category in [("aws", "AWS"), ("tdx", "TDX"), ("platform", "發行與推播")]]
    due = min(date.fromisoformat(item["verified_on"]) + timedelta(days=int(item["review_days"]))
              for item in reviewed.values())
    note(story, "費率核對日　" + "　／　".join(rates) + f"。本版所列項目最早的複核日為 {due.isoformat()}。")
    if change_summary:
        if change_summary["rows"]:
            note(story, "本次變更影響的情境、月費與年費增減，列在末頁「與上次估算的差額」。")
        else:
            note(story, f"與上次核對相比，{change_summary['unchanged']} 組情境與使用模式的月費及年費差額均為 NT$0。")
    section(story, "各情境每月支出", "單位為新臺幣。各分項顯示至小數點後兩位，總額依未取整數字計算。")
    grid(story, ["範圍 · 月活躍用戶", "模式", "主機＋IP", "磁碟", "備份", "外傳", "推播", "TDX", "Apple 年費分攤", "月總額"],
         details, [158, 79, 71, 57, 56, 65, 49, 60, 84, 80], numbers=range(2,10), accents=(9,), size=9.45, pad=3.2)
    note(story, "地圖與改道共用後端採集結果。遠端推播本身的服務費用列於「推播」，"
         "後端送至發送服務以及手機點開提醒後收到的網路回應計入「外傳」。外部 Google Maps 使用網址開啟導航。")
    return volumes


def usage_page(story, budget, volumes):
    u = budget.config["usage"]
    section(story, "導航量與通知量",
            f"每位月活躍用戶每月查詢地圖 {human(u['map_reads_per_mau'])} 次，平均每次回應 "
            f"{human(u['map_response_bytes'])} bytes。含改道模式另估每人 {human(u['trips_per_mau'])} 趟導航。")
    note(story, f"可服務的導航才建立車格追蹤。假設 {percent(u['occupied_fraction'])} 的追蹤行程遇到原格被占用，"
         f"其中 {percent(u['accept_fraction_of_occupied'])} 接受改道，{percent(u['second_notice_fraction_of_occupied'])} 稍後再收到一次"
         f"附近空位通知。每則通知有 {percent(u['open_fraction_of_notices'])} 被點開，發送預留 {percent(u['push_retry_fraction'])} 重試。")
    grid(story, ["範圍 · 月活躍用戶", "可服務比例", "追蹤行程", "原格被占用", "接受改道", "遠端通知", "點開", "含重送嘗試"],
         volumes, [170, 87, 94, 91, 84, 85, 77, 90], numbers=range(1,8), accents=(4,5), size=10.2)
    subtitle(story, "從趟數換算網路流量")
    note(story, f"每位用戶估 {human(u['registration_calls_per_mau'])} 次裝置登記或更新，每趟估 "
         f"{human(u['controls_per_trip'])} 次行程控制回應。每次點開通知另估 {human(u['controls_per_open'])} 次重查、"
         f"{human(u['extra_map_reads_per_open'])} 次地圖刷新。接受改道增加 {human(u['controls_per_accept'])} 次控制回應。")
    note(story, f"每個小型控制回應抓 {human(u['control_response_bytes'])} bytes，從後端送往推播服務的請求抓 "
         f"{human(u['push_wire_bytes'])} bytes。到期提醒與步行辨識使用本機功能，只有遠端事件進入發送模型。")
    note(story, f"App 地圖在前景的一般刷新間隔為 {human(budget.config['behavior']['map_poll_seconds'])} 秒，"
         "接近到期或斷線復原時會提早重查。每人每月查詢量須用實際連線次數校正。")
    note(story, "登記設備、尖峰同時追蹤、原格被占用、使用者接受、通知點開與重送率可用正式觀測值校正。"
         "新城市若只提供路段或停車場餘位，須同步調整可服務行程比例。")


def capacity_page(story, budget):
    c = budget.config
    aws, usage, platform = c["aws"], c["usage"], c["platform"]
    section(story, "儲存、備份與主機容量",
            f"模型採 AWS 區域 {aws['region']}，每個估算月 {c['basis']['month_days']} 天，"
            f"預算匯率 US$1＝NT${human(c['basis']['twd_per_usd'])}。")
    grid(story, ["主機", "US$／小時", "基礎磁碟 GiB", "基礎快照 GiB", "可用於用戶資料 GiB"],
         [[h["name"], human(h["usd_hour"]), human(h["base_disk_gib"]), human(h["base_snapshot_gib"]),
           human(h["spare_disk_gib"])] for h in aws["hosts"].values()],
         [156, 129, 143, 156, 186], numbers=(1,2,3,4), size=10.3, pad=4)
    egress = "、".join(f"計費量至 {human(t['through_billable_gib'])} GiB 時每 GiB US${human(t['usd_per_gib'])}"
                       for t in aws["egress_tiers"])
    note(story, f"公有 IPv4 每小時 US${human(aws['ipv4_usd_hour'])}，gp3 磁碟每 GiB 月 US${human(aws['gp3_usd_gib_month'])}，"
         f"快照每 GiB 月 US${human(aws['snapshot_usd_gib_month'])}。帳戶可用免費外傳 {human(aws['free_egress_gib'])} GiB，"
         f"超出後按級距計費（{egress}）。")
    subtitle(story, "估計留存量")
    grid(story, ["資料類型", "保留與估量方式"], [
        ["存取日誌", f"每次請求 {human(usage['log_bytes_per_request'])} bytes，保留 {human(usage['log_days'])} 天。用戶共用後端地圖，收藏存在手機。"],
        ["行程與通知佇列", f"每筆追蹤估 {human(usage['watch_bytes'])} bytes，每個事件 {human(usage['event_bytes'])} bytes，預算估留存 {human(usage['trip_days'])} 天。追蹤到期 {human(c['behavior']['expired_watch_grace_days'])} 天後，於後續行程資料匯入時清理。"],
        ["設備登記", f"每筆含索引估 {human(usage['device_bytes'])} bytes，保留安裝數估月活躍用戶的 {human(usage['registered_devices_per_mau'])} 倍。"],
        ["磁碟與備份", f"新增資料超過預留空間時，每次加租 {human(aws['disk_growth_gib'])} GiB。每日快照保留 {human(usage['snapshot_days'])} 天，含仍須保留的日誌與行程變更區塊。"],
    ], [148, 622], size=10.3, pad=4)
    note(story, f"推播服務費按每次發送 NT${human(platform['push_twd_per_send'])} 試算。"
         f"Google Play 首次註冊 US${human(platform['google_play_onetime_usd'])} 另列一次性費用。"
         "每批匯入仍會檢查活躍行程，需依實際 CPU、資料庫用量和發送積壓驗證主機容量。")
    worker_code = min(budget.hosts, key=lambda code: budget.hosts[code]["usd_hour"])
    worker = budget.hosts[worker_code]
    worker_twd = ((worker["usd_hour"] + budget.aws["ipv4_usd_hour"]) * 24 * budget.days
                  + worker["base_disk_gib"] * budget.aws["gp3_usd_gib_month"]) * budget.fx
    worker_name = aws["hosts"][worker_code]["name"]
    note(story, f"若另設獨立發送器，以 {worker_name}、{human(worker['base_disk_gib'])} GiB gp3 及一個公有 IPv4 "
         f"估算，另加約 NT${fmt(worker_twd)}／月，其備份與外傳另計。")
    sc = max(budget.scenarios, key=lambda item: budget.calc(item, True)["total"])
    baseline = budget.calc(sc, True)
    longer = max(budget.days, budget.usage["trip_days"] * 2)
    extended = budget.calc(sc, True, retention=longer)
    note(story, f"以{budget.scopes[sc['scope']].name}、{fmt(sc['mau'])} 位用戶為例，若行程與事件改保留 "
         f"{human(longer)} 天，每月含改道由 NT${fmt(baseline['total'],2)} 變為 NT${fmt(extended['total'],2)}。")


def subscription_page(story, budget):
    tdx = budget.config["tdx"]
    section(story, "TDX 訂閱與可供應縣市", "按各範圍的完整採集批次估算需求，再選可滿足點數與呼叫頻率的方案。"
            "手機沿用後端已匯入資料，同一範圍的兩種模式共用這項訂閱。")
    rows = []
    for scope in budget.scopes.values():
        rows.append([scope.name, fmt(scope.feeds), fmt(scope.requests), fmt(scope.points[1], 2), scope.plan,
                     fmt(scope.allowances[1]), fmt(scope.prices[1]),
                     f"{fmt(scope.prices[0])} 至 {fmt(scope.prices[2])}"])
    grid(story, ["範圍", "資料組數", "月請求數", "需求含餘裕", "建議級別", "點數／月", "月費 NT$", "低至高量 NT$"],
         rows, [145,74,99,110,63,86,83,110], numbers=(1,2,3,5,6,7), accents=(4,5,6))
    mb = "／".join(human(v) for v in tdx["mb_per_feed_poll"])
    note(story, f"每組每 {human(tdx['poll_minutes'])} 分鐘採集一次，每輪 {human(tdx['requests_per_feed_poll'])} 次請求。"
         f"低、中、高用量分別抓每輪 {mb} MB，每 {human(tdx['requests_per_point'])} 次與 {human(tdx['mb_per_point'])}"
         f" MB 各扣一點，加總後預留 {percent(tdx['reserve_fraction'])} 用量。首頁採中量。")
    subtitle(story, "縣市供應資料")
    labels = {"bay":"路邊逐格", "segment":"路段餘位", "lot":"路外停車場餘位"}
    grid(story, ["已上架類別", "供應縣市"],
         [["、".join(labels[v] for v in group["layers"]) or "以上類別均未列為縣市自動供應", "、".join(group["cities"])]
          for group in budget.config["coverage"]], [290,480], size=10, pad=4)
    groups = budget.config["coverage"]
    counts = [sum(len(group["cities"]) for group in groups if key in group["layers"]) for key in labels]
    total = sum(len(group["cities"]) for group in groups if group["layers"])
    behavior = budget.config["behavior"]
    note(story, f"供應逐格、路段、停車場動態的縣市分別為 {counts[0]}、{counts[1]}、{counts[2]} 個，合計涵蓋 {total} 個不同縣市。"
         f"改道以原目的格附近 {human(behavior['alternative_radius_m'])} 公尺查詢可停車格，終端在觀測滿 "
         f"{human(behavior['spot_validity_minutes'])} 分鐘後撤下可停標示。")
    note(story, behavior["status"])


def reviews_page(story, budget, messages, as_of):
    section(story, "資料來源與複核紀錄", "下表列出費率與假設上次核對的日期。PDF 的估算日期代表產出使用的基準日，"
            "更新費率或結束一次複核後，應在參數檔記下實際查核日與依據。")
    rows = []
    for item in budget.config["reviews"].values():
        checked = date.fromisoformat(item["verified_on"])
        days = item["review_days"]
        due = checked + timedelta(days=int(days))
        mark = "（待複核）" if as_of >= due else ""
        rows.append([item["name"], checked.isoformat(), due.isoformat() + mark, item["evidence"]])
    grid(story, ["查核項目", "上次核對日", "下次複核日", "核對依據與適用範圍"], rows,
         [170,95,125,380], size=9.7, pad=4)
    if messages:
        subtitle(story, "待複核事項")
        for message in messages:
            note(story, str(message))
    subtitle(story, "官方查核入口")
    for item in budget.config["reviews"].values():
        links = [
            f'<link href={quoteattr(url)} color="#165E50"><u>{escape(label)}</u></link>'
            for label, url in item["sources"].items() if url.startswith(("https://","http://"))
        ]
        if links:
            story.extend([paragraph(f'{escape(item["name"])}　{"　·　".join(links)}', 9.9, markup=True), Spacer(1,4)])


def render(budget, output: Path, as_of: date, *, fingerprint: str = "", review_messages=(), change_summary=None):
    register_fonts()
    story = []
    volumes = summary_pages(story, budget, review_messages, change_summary)
    usage_page(story, budget, volumes)
    capacity_page(story, budget)
    subscription_page(story, budget)
    reviews_page(story, budget, review_messages, as_of)
    if change_summary and change_summary["rows"]:
        section(story, "與上次估算的差額", "單位為新臺幣。正數表示增加，負數表示減少。新增或移除的情境以破折號表示無對照金額。")
        grid(story, ["服務範圍（機型）", "月活躍用戶", "使用模式", "月費差額", "年費差額"],
             change_summary["rows"], [220, 110, 150, 145, 145], numbers=(1, 3, 4), accents=(3, 4))
        if change_summary["unchanged"]:
            note(story, f"另有 {change_summary['unchanged']} 組情境與使用模式的月費及年費差額均為 NT$0。")
    doc = SimpleDocTemplate(
        str(output), pagesize=PAPER, leftMargin=MARGIN, rightMargin=MARGIN, topMargin=44, bottomMargin=36,
        title="ParkingFinder｜全臺停車地圖與導航改道營運預算", author="ParkingFinder",
        subject="臺灣雙平台每月與年度營運預算", keywords=f"parkingfinder-cost-inputs-{fingerprint}",
        lang="zh-TW", invariant=1, pageCompression=1,
    )

    def decorate(canvas, document):
        width, height = PAPER
        canvas.saveState()
        canvas.setFillColor(GREEN)
        canvas.setFont("Helvetica-Bold", 12)
        canvas.drawString(MARGIN+6, height-24, "ParkingFinder")
        canvas.setFillColor(MUTED)
        canvas.setFont("BudgetText", 9)
        canvas.drawRightString(width-MARGIN-6, height-24, f"估算日期　{as_of.isoformat()}")
        canvas.drawRightString(width-MARGIN-6, 19, f"營運成本估算　／　{document.page}")
        canvas.setStrokeColor(BORDER)
        canvas.setLineWidth(.55)
        for y in (height-33,31):
            canvas.line(MARGIN+6, y, width-MARGIN-6, y)
        canvas.restoreState()

    doc.build(story, onFirstPage=decorate, onLaterPages=decorate)
