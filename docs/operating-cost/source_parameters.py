"""Compare repository defaults with the assumptions used for the operating budget."""
import re
from decimal import Decimal


# Match the production call site or assignment. An unfamiliar expression requires
# review instead of accepting the last known value after a refactor.
GO_DURATION = r"(?:(?P<amount>\d+)\s*\*\s*)?time\.(?P<unit>Second|Minute|Hour)"
READERS = {
    "map_poll": r"^\s*const normal\s*=\s*Duration\(\s*(?P<unit>seconds|minutes):\s*(?P<amount>\d+)\s*\);",
    "layer_schedule": r"\},\s*&cache,\s*\*cacheFile,\s*os\.Stdout,\s*" + GO_DURATION + r"\s*\)",
    "import_window": r"^\s*window\s*:=\s*" + GO_DURATION + r"\s*$",
    "candidate_radius": r"ST_DWithin\(\s*m\.point::geography,\s*[oe]\.point::geography,\s*(?P<amount>\d+)\s*\)",
    "watch_cleanup": r"DELETE FROM tdx_tainan_watches WHERE expires_at\s*<\s*\$1::timestamptz\s*-\s*interval '(?P<amount>\d+) days?'",
}
SECONDS = {"seconds": 1, "minutes": 60, "Second": 1, "Minute": 60, "Hour": 3600}


def parameter_warnings(group, config, workspace):
    warnings = []
    values = {}
    for key in group["parameters"]:
        current = config
        for part in key.split("."):
            if not isinstance(current, dict) or part not in current:
                warnings.append(f"成本參數 {key} 已不存在，請核對參數對照。")
                break
            current = current[part]
        else:
            values[key] = current

    for binding in group.get("bindings", []):
        key, path, reader = binding["parameter"], binding["path"], binding["reader"]
        if reader not in READERS or key not in values or path not in group["paths"]:
            warnings.append(f"{key} 的來源對照無效，請核對 {path} 與實作清單。")
            continue
        source = workspace / path
        if not source.is_file():
            warnings.append(f"{key} 缺少實作來源 {path}。")
            continue
        matches = list(re.finditer(READERS[reader], source.read_text(encoding="utf-8"), re.MULTILINE))
        if len(matches) != 1:
            warnings.append(f"{key} 無法從 {path} 唯一讀出程式預設值，請核對實作及讀取規則。")
            continue
        parts = matches[0].groupdict()
        value = Decimal(parts["amount"] or 1)
        if "unit" in parts:
            value *= SECONDS[parts["unit"]]
            if key.endswith("_minutes"):
                value /= 60
        if value != Decimal(str(values[key])):
            warnings.append(f"{key} 的成本參數為 {values[key]}，{path} 的程式預設為 {value}。")
    return warnings
