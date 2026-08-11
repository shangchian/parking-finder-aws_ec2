-- 建立 parking_spots 資料表
CREATE TABLE IF NOT EXISTS parking_spots (
    sid             VARCHAR(50) PRIMARY KEY,      -- 系統內部車位代碼
    imei            VARCHAR(50) UNIQUE NOT NULL,  -- 感測器 IMEI
    iccid           VARCHAR(50),                  -- SIM 卡編號
    location_name   TEXT,                         -- 位置名稱 (可選)
    geom            geometry(Point, 4326),        -- GPS 經緯度座標
    installed_at    TIMESTAMP DEFAULT NOW(),      -- 安裝時間
    updated_at      TIMESTAMP DEFAULT NOW()       -- 更新時間
);

-- 建立索引
CREATE INDEX IF NOT EXISTS idx_parking_spots_imei ON parking_spots(imei);
CREATE INDEX IF NOT EXISTS idx_parking_spots_geom ON parking_spots USING GIST(geom);

-- 插入測試資料（可選）
-- 4326 是 EPSG（European Petroleum Survey Group）座標系統代碼，代表使用 WGS 84（World Geodetic System 1984） — 也就是全世界常用的 GPS 經緯度座標系統。
--INSERT INTO parking_spots (sid, imei, iccid, geom)
--VALUES
--('D99317', 'GH-L601-TEST001', '898604A2201234567890', ST_SetSRID(ST_MakePoint(120.2219, 22.9958), 4326))
--ON CONFLICT DO NOTHING;
