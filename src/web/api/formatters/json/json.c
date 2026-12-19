// SPDX-License-Identifier: GPL-3.0-or-later

#include "json.h"
#include "../jsonwrap-internal.h"
#include "web/mcp/mcp.h"
#include "libnetdata/json/json-keys.h"

#define JSON_DATES_JS 1
#define JSON_DATES_TIMESTAMP 2

// the google visualization flavor (datatable + google_json) emits labels as
// single-quoted JavaScript strings - escape the delimiter and the backslash;
// control characters become \u escapes, which JavaScript accepts too
static void rrdr2json_single_quoted_strcat(BUFFER *wb, const char *txt) {
    for(const unsigned char *t = (const unsigned char *)txt; *t ; t++) {
        if(unlikely(*t < ' '))
            buffer_sprintf(wb, "\\u%04X", (unsigned)*t);
        else {
            if(unlikely(*t == '\\' || *t == '\''))
                buffer_putc(wb, '\\');
            buffer_putc(wb, (char)*t);
        }
    }
}

void rrdr2json(RRDR *r, BUFFER *wb, RRDR_OPTIONS options, int datatable) {
    json_keys_init((options & RRDR_OPTION_LONG_JSON_KEYS) ? JSON_KEYS_OPTION_LONG_KEYS : 0);
    
    //netdata_log_info("RRD2JSON(): %s: BEGIN", r->st->id);
    int row_annotations = 0, dates, dates_with_new = 0;
    char kq[2] = "",                        // key quote
            sq[2] = "",                     // string quote
            pre_label[101] = "",            // before each label
            post_label[101] = "",           // after each label
            pre_date[101] = "",             // the beginning of line, to the date
            post_date[101] = "",            // closing the date
            pre_value[101] = "",            // before each value
            post_value[101] = "",           // after each value
            post_line[101] = "",            // at the end of each row
            normal_annotation[201] = "",    // default row annotation
            overflow_annotation[201] = "",  // overflow row annotation
            data_begin[101] = "",           // between labels and values
            finish[101] = "",               // at the end of everything
            object_rows_time[101] = "";

    if(datatable) {
        dates = JSON_DATES_JS;
        if( options & RRDR_OPTION_GOOGLE_JSON ) {
            kq[0] = '\0';
            sq[0] = '\'';
        }
        else {
            kq[0] = '"';
            sq[0] = '"';
        }
        row_annotations = 1;
        snprintfz(pre_date,   100, "        {%sc%s:[{%sv%s:%s", kq, kq, kq, kq, sq);
        snprintfz(post_date,  100, "%s}", sq);
        snprintfz(pre_label,  100, ",\n     {%sid%s:%s%s,%slabel%s:%s", kq, kq, sq, sq, kq, kq, sq);
        snprintfz(post_label, 100, "%s,%spattern%s:%s%s,%stype%s:%snumber%s}", sq, kq, kq, sq, sq, kq, kq, sq, sq);
        snprintfz(pre_value,  100, ",{%sv%s:", kq, kq);
        strcpy(post_value,         "}");
        strcpy(post_line,          "]}");
        snprintfz(data_begin, 100, "\n  ],\n    %srows%s:\n [\n", kq, kq);
        strcpy(finish,             "\n        ]\n    }");

        snprintfz(overflow_annotation, 200, ",{%sv%s:%sRESET OR OVERFLOW%s},{%sv%s:%sThe counters have been wrapped.%s}", kq, kq, sq, sq, kq, kq, sq, sq);
        snprintfz(normal_annotation,   200, ",{%sv%s:null},{%sv%s:null}", kq, kq, kq, kq);

        buffer_sprintf(wb, "{\n %scols%s:\n [\n", kq, kq);
        buffer_sprintf(wb, "        {%sid%s:%s%s,%slabel%s:%stime%s,%spattern%s:%s%s,%stype%s:%sdatetime%s},\n", kq, kq, sq, sq, kq, kq, sq, sq, kq, kq, sq, sq, kq, kq, sq, sq);
        buffer_sprintf(wb, "        {%sid%s:%s%s,%slabel%s:%s%s,%spattern%s:%s%s,%stype%s:%sstring%s,%sp%s:{%srole%s:%sannotation%s}},\n", kq, kq, sq, sq, kq, kq, sq, sq, kq, kq, sq, sq, kq, kq, sq, sq, kq, kq, kq, kq, sq, sq);
        buffer_sprintf(wb, "        {%sid%s:%s%s,%slabel%s:%s%s,%spattern%s:%s%s,%stype%s:%sstring%s,%sp%s:{%srole%s:%sannotationText%s}}", kq, kq, sq, sq, kq, kq, sq, sq, kq, kq, sq, sq, kq, kq, sq, sq, kq, kq, kq, kq, sq, sq);

        // remove the valueobjects flag
        // google wants its own keys
        if(options & RRDR_OPTION_OBJECTSROWS)
            options &= ~RRDR_OPTION_OBJECTSROWS;
    }
    else {
        kq[0] = '"';
        sq[0] = '"';
        if(options & RRDR_OPTION_GOOGLE_JSON) {
            dates = JSON_DATES_JS;
            dates_with_new = 1;
        }
        else {
            dates = JSON_DATES_TIMESTAMP;
            dates_with_new = 0;
        }
        if( options & RRDR_OPTION_OBJECTSROWS )
            strcpy(pre_date, "            {");
        else
            strcpy(pre_date, "            [");
        strcpy(pre_label,  ",\"");
        strcpy(post_label, "\"");
        strcpy(pre_value,  ",");
        if( options & RRDR_OPTION_OBJECTSROWS )
            strcpy(post_line, "}");
        else
            strcpy(post_line, "]");
        snprintfz(data_begin, 100, "],\n        %sdata%s:[\n", kq, kq);
        strcpy(finish,             "\n        ]\n    }");

        buffer_sprintf(wb, "{\n        %slabels%s:[", kq, kq);
        buffer_sprintf(wb, "%stime%s", sq, sq);

        if( options & RRDR_OPTION_OBJECTSROWS )
            snprintfz(object_rows_time, 100, "%stime%s: ", kq, kq);

    }

    size_t pre_value_len = strlen(pre_value);
    size_t post_value_len = strlen(post_value);
    size_t pre_label_len = strlen(pre_label);
    size_t post_label_len = strlen(post_label);
    size_t pre_date_len = strlen(pre_date);
    size_t post_date_len = strlen(post_date);
    size_t post_line_len = strlen(post_line);
    size_t normal_annotation_len = strlen(normal_annotation);
    size_t overflow_annotation_len = strlen(overflow_annotation);
    size_t object_rows_time_len = strlen(object_rows_time);

    // RFC3339 buffer - allocated once and reused
    char rfc3339_buf[RFC3339_MAX_LENGTH];

    // -------------------------------------------------------------------------
    // print the JSON header

    long c, i;
    const long used = (long)r->d;

    // print the header lines
    for(c = 0, i = 0; c < used ; c++) {
        if(!rrdr_dimension_should_be_exposed(r->od[c], options))
            continue;

        buffer_fast_strcat(wb, pre_label, pre_label_len);
        // dimension names can carry any character (label values become
        // names under group_by=label) - escape them or the JSON breaks;
        // the escaping must match the active string quote
        if(unlikely(sq[0] == '\''))
            rrdr2json_single_quoted_strcat(wb, string2str(r->dn[c]));
        else
            buffer_json_strcat(wb, string2str(r->dn[c]));
        buffer_fast_strcat(wb, post_label, post_label_len);
        i++;
    }

    if(!i) {
        buffer_fast_strcat(wb, pre_label, pre_label_len);
        buffer_fast_strcat(wb, "no data", 7);
        buffer_fast_strcat(wb, post_label, post_label_len);
    }
    size_t total_number_of_dimensions = i;

    // print the beginning of row data
    buffer_strcat(wb, data_begin);

    // if all dimensions are hidden, print a null
    if(!i) {
        buffer_strcat(wb, finish);
        return;
    }

    long start = 0, end = rrdr_rows(r), step = 1;
    if(!(options & RRDR_OPTION_REVERSED)) {
        start = rrdr_rows(r) - 1;
        end = -1;
        step = -1;
    }

    // The most one row writes, reserved before each row so that nothing inside it has to
    // grow the buffer (rrdr_output_reserve()). With objectsrows every value repeats its
    // dimension name, JSON-escaped (buffer_json_escaped_length_max()).
    size_t name_bytes = 0;
    if(unlikely(options & RRDR_OPTION_OBJECTSROWS)) {
        for(c = 0; c < used ; c++) {
            if(!rrdr_dimension_should_be_exposed(r->od[c], options))
                continue;

            size_t len = buffer_json_escaped_length_max(string2str(r->dn[c]));
            if(len > name_bytes) name_bytes = len;
        }
        name_bytes = name_bytes + 4;
    }

    // Numbers print at most NETDATA_DOUBLE_MAX_PRINTED_LENGTH; the in-place printers ask for
    // DOUBLE_MAX_LENGTH of free space before writing, which one slack per row covers.
    const size_t row_bytes =
        DOUBLE_MAX_LENGTH +
        2 + pre_date_len + object_rows_time_len + 4 + RFC3339_MAX_LENGTH + NETDATA_DOUBLE_MAX_PRINTED_LENGTH + post_date_len +
        MAX(normal_annotation_len, overflow_annotation_len) + post_line_len + 16 +
        total_number_of_dimensions * (pre_value_len + name_bytes + NETDATA_DOUBLE_MAX_PRINTED_LENGTH + post_value_len);

    // for each line in the array
    for(i = start; i != end ;i += step) {
        if(unlikely(!rrdr_output_reserve(r, wb, row_bytes)))
            break;

        NETDATA_DOUBLE *cn = &r->v[ i * r->d ];
        RRDR_VALUE_FLAGS *co = &r->o[ i * r->d ];
        NETDATA_DOUBLE *ar = &r->ar[ i * r->d ];

        time_t now = r->t[i];

        if(dates == JSON_DATES_JS) {
            // generate the local date time
            struct tm tmbuf, *tm = localtime_r(&now, &tmbuf);
            if(!tm) {
                netdata_log_error("localtime_r() failed."); continue; }

            if(likely(i != start)) buffer_fast_strcat(wb, ",\n", 2);
            buffer_fast_strcat(wb, pre_date, pre_date_len);

            if( options & RRDR_OPTION_OBJECTSROWS )
                buffer_fast_strcat(wb, object_rows_time, object_rows_time_len);

            if(unlikely(dates_with_new))
                buffer_fast_strcat(wb, "new ", 4);

            buffer_jsdate(wb, tm->tm_year + 1900, tm->tm_mon, tm->tm_mday, tm->tm_hour, tm->tm_min, tm->tm_sec);

            buffer_fast_strcat(wb, post_date, post_date_len);

            if(unlikely(row_annotations)) {
                // google supports one annotation per row
                int annotation_found = 0;
                for(c = 0; c < used ; c++) {
                    if(unlikely(!(r->od[c] & RRDR_DIMENSION_QUERIED))) continue;

                    if(unlikely(co[c] & RRDR_VALUE_RESET)) {
                        buffer_fast_strcat(wb, overflow_annotation, overflow_annotation_len);
                        annotation_found = 1;
                        break;
                    }
                }
                if(likely(!annotation_found))
                    buffer_fast_strcat(wb, normal_annotation, normal_annotation_len);
            }
        }
        else {
            // print the timestamp of the line
            if(likely(i != start))
                buffer_fast_strcat(wb, ",\n", 2);

            buffer_fast_strcat(wb, pre_date, pre_date_len);

            if(unlikely( options & RRDR_OPTION_OBJECTSROWS ))
                buffer_fast_strcat(wb, object_rows_time, object_rows_time_len);

            if(unlikely(options & RRDR_OPTION_RFC3339)) {
                // Output RFC3339 timestamp
                usec_t timestamp_ut = (usec_t)r->t[i] * USEC_PER_SEC;
                rfc3339_datetime_ut(rfc3339_buf, sizeof(rfc3339_buf), timestamp_ut, 0, true);
                buffer_strcat(wb, "\"");
                buffer_strcat(wb, rfc3339_buf);
                buffer_strcat(wb, "\"");
            }
            else {
                buffer_print_netdata_double(wb, (NETDATA_DOUBLE) r->t[i]);

                // in ms
                if(unlikely(options & RRDR_OPTION_MILLISECONDS))
                    buffer_fast_strcat(wb, "000", 3);
            }

            buffer_fast_strcat(wb, post_date, post_date_len);
        }

        // for each dimension
        for(c = 0; c < used ;c++) {
            if(!rrdr_dimension_should_be_exposed(r->od[c], options))
                continue;

            NETDATA_DOUBLE n;
            if(unlikely(options & RRDR_OPTION_INTERNAL_AR))
                n = ar[c];
            else
                n = cn[c];

            buffer_fast_strcat(wb, pre_value, pre_value_len);

            if(unlikely( options & RRDR_OPTION_OBJECTSROWS )) {
                // the row object keys repeat the dimension names - escape them
                // like the header (datatable clears this option, so the key
                // quote is always ")
                buffer_fast_strcat(wb, "\"", 1);
                buffer_json_strcat(wb, string2str(r->dn[c]));
                buffer_fast_strcat(wb, "\": ", 3);
            }

            if(co[c] & RRDR_VALUE_EMPTY && !(options & (RRDR_OPTION_INTERNAL_AR))) {
                if(unlikely(options & RRDR_OPTION_NULL2ZERO))
                    buffer_fast_strcat(wb, "0", 1);
                else
                    buffer_fast_strcat(wb, "null", 4);
            }
            else
                buffer_print_netdata_double(wb, n);

            buffer_fast_strcat(wb, post_value, post_value_len);
        }

        buffer_fast_strcat(wb, post_line, post_line_len);
    }

    buffer_strcat(wb, finish);
    //netdata_log_info("RRD2JSON(): %s: END", r->st->id);
}

void rrdr2json_v2(RRDR *r, BUFFER *wb) {
    QUERY_TARGET *qt = r->internal.qt;
    RRDR_OPTIONS options = qt->window.options;

    // aggregatable results need the per-point counts, but an RRDR without
    // group-by (a v1 query) has no gbc array to read them from
    bool send_count = query_target_aggregatable(qt) && r->gbc;
    bool send_hidden = send_count && r->vh && query_has_group_by_aggregation_percentage(qt);

    buffer_json_member_add_object(wb, "result");

    if(options & RRDR_OPTION_MCP_INFO)
        buffer_json_member_add_string(wb, "info", MCP_QUERY_INFO_RESULT_SECTION);

    buffer_json_member_add_array(wb, "labels");
    buffer_json_add_array_item_string(wb, "time");
    long d, i;
    const long used = (long)r->d;
    for(d = 0, i = 0; d < used ; d++) {
        if(!rrdr_dimension_should_be_exposed(r->od[d], options))
            continue;

        buffer_json_add_array_item_string(wb, string2str(r->di[d]));
        i++;
    }
    buffer_json_array_close(wb); // labels

    buffer_json_member_add_object(wb, JSKEY(point_schema));
    {
        size_t point_count = 0;
        buffer_json_member_add_uint64(wb, "value", point_count++);
        buffer_json_member_add_uint64(wb, JSKEY(anomaly_rate), point_count++);
        buffer_json_member_add_uint64(wb, JSKEY(point_annotations), point_count++);
        if (send_count)
            buffer_json_member_add_uint64(wb, "count", point_count++);
        if (send_hidden)
            buffer_json_member_add_uint64(wb, "hidden", point_count++);
    }
    buffer_json_object_close(wb); // point

    buffer_json_member_add_array(wb, "data");
    if(i) {
        long start = 0, end = rrdr_rows(r), step = 1;
        if (!(options & RRDR_OPTION_REVERSED)) {
            start = rrdr_rows(r) - 1;
            end = -1;
            step = -1;
        }

        // The most one row writes, reserved before each row so that nothing inside it has
        // to grow the buffer (rrdr_output_reserve()): the time, and per exposed dimension a
        // point of its numbers (value, anomaly rate, annotations, count, hidden) and its
        // brackets. Unless minified, the point opens on a new indented line; each number is
        // charged a newline and indentation too, which only BUFFER_JSON_OPTIONS_NEWLINE_ON_ARRAY_ITEMS
        // would write - the responses do not set it, so that is slack. Numbers print at most
        // NETDATA_DOUBLE_MAX_PRINTED_LENGTH (integers less); the in-place printers ask for
        // DOUBLE_MAX_LENGTH of free space before writing, which one slack per row covers.
        // buffer_print_spaces() writes 4 spaces per level, and the numbers sit 3 levels below this one
        const size_t indent = (wb->json.options & BUFFER_JSON_OPTIONS_MINIFY) ? 0 : 1 + 4 * ((size_t)wb->json.depth + 3);
        const size_t numbers = 3 + (send_count ? 1 : 0) + (send_hidden ? 1 : 0);
        const size_t item_bytes = NETDATA_DOUBLE_MAX_PRINTED_LENGTH + 1 + indent;
        const size_t point_bytes = (numbers + 1) * item_bytes;
        const size_t row_bytes = DOUBLE_MAX_LENGTH + RFC3339_MAX_LENGTH + 2 * item_bytes + (size_t)i * point_bytes;

        // for each line in the array
        for (i = start; i != end; i += step) {
            if(unlikely(!rrdr_output_reserve(r, wb, row_bytes)))
                break;

            NETDATA_DOUBLE *cn = &r->v[ i * r->d ];
            NETDATA_DOUBLE *ch = send_hidden ? &r->vh[i * r->d ] : NULL;
            RRDR_VALUE_FLAGS *co = &r->o[ i * r->d ];
            NETDATA_DOUBLE *ar = &r->ar[ i * r->d ];
            uint32_t *gbc = r->gbc ? &r->gbc[ i * r->d ] : NULL;
            time_t now = r->t[i];

            buffer_json_add_array_item_array(wb); // row

            if (options & RRDR_OPTION_MILLISECONDS)
                buffer_json_add_array_item_time_ms(wb, now); // the time
            else
                buffer_json_add_array_item_time_t_formatted(wb, now, options & RRDR_OPTION_RFC3339); // the time

            for (d = 0; d < used; d++) {
                if (!rrdr_dimension_should_be_exposed(r->od[d], options))
                    continue;

                RRDR_VALUE_FLAGS o = co[d];

                buffer_json_add_array_item_array(wb); // point

                // add the value
                NETDATA_DOUBLE n = cn[d];

                if(o & RRDR_VALUE_EMPTY) {
                    if (unlikely(options & RRDR_OPTION_NULL2ZERO))
                        buffer_json_add_array_item_double(wb, 0);
                    else
                        buffer_json_add_array_item_double(wb, NAN);
                }
                else
                    buffer_json_add_array_item_double(wb, n);

                // add the anomaly
                buffer_json_add_array_item_double(wb, ar[d]);

                // add the point annotations
                buffer_json_add_array_item_uint64(wb, o);

                // add the count
                if(send_count)
                    buffer_json_add_array_item_uint64(wb, gbc[d]);
                if(send_hidden)
                    buffer_json_add_array_item_double(wb, ch[d]);

                buffer_json_array_close(wb); // point
            }

            buffer_json_array_close(wb); // row
        }
    }

    buffer_json_array_close(wb); // data

    buffer_json_object_close(wb); // annotations
}
