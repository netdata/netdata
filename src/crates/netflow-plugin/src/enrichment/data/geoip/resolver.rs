use super::*;

fn warn_unexpected_geoip_lookup_error(
    database_kind: &'static str,
    err: &maxminddb::MaxMindDbError,
) {
    static ASN_LOOKUP_WARNED: std::sync::Once = std::sync::Once::new();
    static GEO_LOOKUP_WARNED: std::sync::Once = std::sync::Once::new();

    let warned = match database_kind {
        "asn" => &ASN_LOOKUP_WARNED,
        _ => &GEO_LOOKUP_WARNED,
    };

    warned.call_once(|| {
        tracing::warn!(
            "geoip: unexpected {} lookup error; ignoring subsequent lookup errors in this process: {}",
            database_kind,
            err
        );
    });
}

fn lookup_geoip_record<T>(
    db: &GeoIpDatabaseReader,
    address: IpAddr,
    database_kind: &'static str,
) -> Option<T>
where
    T: for<'de> serde::Deserialize<'de>,
{
    // Skip IPv6 lookups against IPv4-only databases; maxminddb would otherwise
    // return an InvalidInput error that we would have to detect by message.
    if address.is_ipv6() && db.metadata().ip_version == 4 {
        return None;
    }

    match db.lookup(address).and_then(|record| record.decode::<T>()) {
        Ok(Some(record)) => Some(record),
        Ok(None) => None,
        Err(err) => {
            warn_unexpected_geoip_lookup_error(database_kind, &err);
            None
        }
    }
}

impl GeoIpResolver {
    pub(crate) fn from_config(config: &GeoIpConfig) -> Result<Option<Self>> {
        if config.asn_database.is_empty() && config.geo_database.is_empty() {
            return Ok(None);
        }

        let asn_databases = load_geoip_readers(
            &config.asn_database,
            "enrichment.geoip.asn_database",
            config.optional,
        )?;
        let geo_databases = load_geoip_readers(
            &config.geo_database,
            "enrichment.geoip.geo_database",
            config.optional,
        )?;

        let signature =
            build_geoip_signature(&config.asn_database, &config.geo_database, config.optional)?;

        Ok(Some(Self {
            asn_paths: config.asn_database.clone(),
            geo_paths: config.geo_database.clone(),
            optional: config.optional,
            asn_databases,
            geo_databases,
            signature,
            last_reload_check: Instant::now(),
        }))
    }

    pub(crate) fn refresh_if_needed(&mut self) {
        if self.last_reload_check.elapsed() < GEOIP_RELOAD_CHECK_INTERVAL {
            return;
        }

        let next_signature =
            match build_geoip_signature(&self.asn_paths, &self.geo_paths, self.optional) {
                Ok(signature) => signature,
                Err(err) => {
                    tracing::warn!("geoip: failed to check database signatures: {}", err);
                    return;
                }
            };
        if next_signature == self.signature {
            self.last_reload_check = Instant::now();
            return;
        }

        match (
            load_geoip_readers(
                &self.asn_paths,
                "enrichment.geoip.asn_database",
                self.optional,
            ),
            load_geoip_readers(
                &self.geo_paths,
                "enrichment.geoip.geo_database",
                self.optional,
            ),
        ) {
            (Ok(asn_databases), Ok(geo_databases)) => {
                self.last_reload_check = Instant::now();
                self.asn_databases = asn_databases;
                self.geo_databases = geo_databases;
                self.signature = next_signature;
                tracing::info!(
                    "geoip: reloaded databases (asn={}, geo={})",
                    self.asn_databases.len(),
                    self.geo_databases.len()
                );
            }
            (Err(err), _) | (_, Err(err)) => {
                tracing::warn!("geoip: reload skipped, keeping previous databases: {}", err);
            }
        }
    }

    pub(crate) fn lookup(&self, address: IpAddr) -> Option<NetworkAttributes> {
        let mut out = NetworkAttributes::default();

        for db in &self.asn_databases {
            if let Some(record) = lookup_geoip_record::<AsnLookupRecord>(db, address, "asn") {
                if let Some(asn) = decode_asn_record(&record) {
                    out.asn = asn;
                }
                if let Some(asn_name) = decode_asn_name(&record) {
                    out.asn_name = asn_name;
                }
                if let Some(ip_class) = decode_ip_class(&record.netdata) {
                    out.ip_class = ip_class;
                }
            }
        }

        for db in &self.geo_databases {
            if let Some(record) = lookup_geoip_record::<GeoLookupRecord>(db, address, "geo") {
                apply_geo_record(&mut out, &record);
            }
        }

        if out.is_empty() { None } else { Some(out) }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn refresh_if_needed_keeps_retry_window_open_after_signature_error() {
        let old_check = Instant::now() - GEOIP_RELOAD_CHECK_INTERVAL - Duration::from_secs(1);
        let mut resolver = GeoIpResolver {
            asn_paths: vec!["/path/that/does/not/exist/asn.mmdb".to_string()],
            geo_paths: Vec::new(),
            optional: false,
            asn_databases: Vec::new(),
            geo_databases: Vec::new(),
            signature: GeoIpDatabasesSignature {
                asn: Vec::new(),
                geo: Vec::new(),
            },
            last_reload_check: old_check,
        };

        resolver.refresh_if_needed();

        assert_eq!(resolver.last_reload_check, old_check);
    }

    #[test]
    fn refresh_if_needed_keeps_retry_window_open_after_reader_reload_error() {
        let dir = tempfile::tempdir().expect("create tempdir");
        let asn_path = dir.path().join("broken-asn.mmdb");
        std::fs::write(&asn_path, b"not-a-maxmind-database").expect("write invalid db");

        let old_check = Instant::now() - GEOIP_RELOAD_CHECK_INTERVAL - Duration::from_secs(1);
        let mut resolver = GeoIpResolver {
            asn_paths: vec![asn_path.to_string_lossy().into_owned()],
            geo_paths: Vec::new(),
            optional: false,
            asn_databases: Vec::new(),
            geo_databases: Vec::new(),
            signature: GeoIpDatabasesSignature {
                asn: Vec::new(),
                geo: Vec::new(),
            },
            last_reload_check: old_check,
        };

        resolver.refresh_if_needed();

        assert_eq!(resolver.last_reload_check, old_check);
    }

    // MMDB data types: https://maxmind.github.io/MaxMind-DB/
    const STRING: u8 = 2;
    const DOUBLE: u8 = 3;
    const UINT16: u8 = 5;
    const UINT32: u8 = 6;
    const MAP: u8 = 7;
    const INT32: u8 = 8;
    const UINT64: u8 = 9;
    const UINT128: u8 = 10;
    const FLOAT: u8 = 15;

    fn control(kind: u8, size: usize) -> Vec<u8> {
        // Sizes from 29 to 284 are stored as 29 plus one extra byte.
        let (size, extra) = match size {
            0..29 => (size as u8, None),
            _ => (29, Some(u8::try_from(size - 29).expect("size fits"))),
        };
        let mut out = if kind <= MAP {
            vec![(kind << 5) | size]
        } else {
            vec![size, kind - MAP]
        };
        out.extend(extra);
        out
    }

    fn field(kind: u8, payload: &[u8]) -> Vec<u8> {
        [control(kind, payload.len()), payload.to_vec()].concat()
    }

    fn text(value: &str) -> Vec<u8> {
        field(STRING, value.as_bytes())
    }

    fn map(entries: &[(&str, Vec<u8>)]) -> Vec<u8> {
        let mut out = control(MAP, entries.len());
        for (key, value) in entries {
            out.extend(text(key));
            out.extend(value);
        }
        out
    }

    /// An IPv4 database with one tree node that maps every address to `record`.
    fn database(record: Vec<u8>) -> GeoIpDatabaseReader {
        let node_count = 1u8;
        let data_pointer = [0, 0, node_count + 16];
        let metadata = map(&[
            ("binary_format_major_version", field(UINT16, &[2])),
            ("binary_format_minor_version", field(UINT16, &[0])),
            ("build_epoch", field(UINT64, &[1])),
            ("database_type", text("Test")),
            ("description", map(&[])),
            ("ip_version", field(UINT16, &[4])),
            ("languages", vec![0, 4]),
            ("node_count", field(UINT32, &[node_count])),
            ("record_size", field(UINT16, &[24])),
        ]);
        let bytes = [
            data_pointer.to_vec(),
            data_pointer.to_vec(),
            vec![0; 16],
            record,
            b"\xab\xcd\xefMaxMind.com".to_vec(),
            metadata,
        ]
        .concat();
        Reader::from_source(bytes).expect("open test database")
    }

    fn lookup(asn: Vec<GeoIpDatabaseReader>, geo: Vec<GeoIpDatabaseReader>) -> NetworkAttributes {
        GeoIpResolver {
            asn_paths: Vec::new(),
            geo_paths: Vec::new(),
            optional: false,
            asn_databases: asn,
            geo_databases: geo,
            signature: GeoIpDatabasesSignature {
                asn: Vec::new(),
                geo: Vec::new(),
            },
            last_reload_check: Instant::now(),
        }
        .lookup("192.0.2.1".parse().expect("test address"))
        .unwrap_or_default()
    }

    fn lookup_asn(number: Vec<u8>) -> NetworkAttributes {
        let record = map(&[
            ("autonomous_system_number", number),
            ("autonomous_system_organization", text("Example")),
        ]);
        lookup(vec![database(record)], Vec::new())
    }

    fn lookup_geo(latitude: Vec<u8>, longitude: Vec<u8>) -> NetworkAttributes {
        let location = map(&[("latitude", latitude), ("longitude", longitude)]);
        let record = map(&[("country", text("GR")), ("location", location)]);
        lookup(Vec::new(), vec![database(record)])
    }

    #[test]
    fn lookup_accepts_as_number_stored_as_any_integer_type() {
        for kind in [UINT16, UINT32, INT32, UINT64, UINT128] {
            let attrs = lookup_asn(field(kind, &[0xfc, 0x00]));
            assert_eq!(attrs.asn, 64_512, "MMDB type {kind}");
            assert_eq!(attrs.asn_name, "Example", "MMDB type {kind}");
        }
    }

    #[test]
    fn lookup_rejects_as_number_that_does_not_fit() {
        let negative = (-1i32).to_be_bytes();
        for (kind, payload) in [
            (INT32, &negative[..]),
            (UINT64, &[1, 0, 0, 0, 1][..]),
            (UINT128, &[1, 0, 0, 0, 1][..]),
        ] {
            let attrs = lookup_asn(field(kind, payload));
            assert_eq!(attrs.asn, 0, "MMDB type {kind}");
        }
    }

    #[test]
    fn lookup_accepts_coordinates_stored_as_any_numeric_type() {
        for (kind, payload) in [
            (DOUBLE, 10f64.to_be_bytes().to_vec()),
            (FLOAT, 10f32.to_be_bytes().to_vec()),
            (UINT16, vec![10]),
            (UINT32, vec![10]),
            (INT32, vec![10]),
            (UINT64, vec![10]),
            (UINT128, vec![10]),
        ] {
            let attrs = lookup_geo(field(kind, &payload), field(kind, &payload));
            assert_eq!(attrs.country, "GR", "MMDB type {kind}");
            assert_eq!(attrs.latitude, "10.000000", "MMDB type {kind}");
            assert_eq!(attrs.longitude, "10.000000", "MMDB type {kind}");
        }
    }

    #[test]
    fn lookup_keeps_negative_integer_and_drops_out_of_range_coordinates() {
        let attrs = lookup_geo(field(UINT16, &[91]), field(INT32, &(-74i32).to_be_bytes()));
        assert_eq!(attrs.country, "GR");
        assert_eq!(attrs.latitude, "");
        assert_eq!(attrs.longitude, "-74.000000");
    }
}
