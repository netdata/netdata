// SPDX-License-Identifier: GPL-3.0-or-later

#include "windows_plugin.h"
#include "windows-internals.h"
#include "libnetdata/os/windows-wmi/windows-wmi.h"

#define _COMMON_PLUGIN_NAME "windows.plugin"
#define _COMMON_PLUGIN_MODULE_NAME "GetSensors"
#include "../common-contexts/common-contexts.h"

#include <windows.h>
#include <wchar.h>

#include <sensorsapi.h>
#include <sensors.h>
#include <propidl.h>

static ISensorManager *pSensorManager = NULL;
static ND_THREAD *sensors_thread_update = NULL;
static netdata_mutex_t sensors_mutex;
static volatile LONG sensors_thread_finished = 0;
static const int SENSORS_THREAD_JOIN_FALLBACK_WAIT_MS = 2000;

#define NETDATA_WIN_SENSOR_STATES (6)
#define NETDATA_WIN_VECTOR_POS (3)

enum netdata_win_sensor_monitored {
    NETDATA_WIN_SENSOR_CELSIUS,
    NETDATA_WIN_SENSOR_POWER_WATTS,
    NETDATA_WIN_SENSOR_CURRENT_AMPS,
    NETDATA_WIN_SENSOR_RELATIVITY_HUMIDITY,
    NETDATA_WIN_SENSOR_LIGHT_LEVEL,
    NETDATA_WIN_SENSOR_DATA_TYPE_LIGHT_TEMPERATURE,
    NETDATA_WIN_SENSOR_VOLTAGE,
    NETDATA_WIN_SENSOR_RESISTENCE,
    NETDATA_WIN_SENSOR_CAPACITANCE_FARAD,
    NETDATA_WIN_SENSOR_INDUCTANCE_HENRY,
    NETDATA_WIN_SENSOR_ATMOSPHERE_PRESSURE,
    NETDATA_WIN_SENSOR_LATITUDE_DEGREES,
    NETDATA_WIN_SENSOR_LONGITUDE_DEGREES,
    NETDATA_WIN_SENSOR_FORCE_NEWTONS,
    NETDATA_WIN_SENSOR_GAUGE_PRESSURE,
    NETDATA_WIN_SENSOR_HUMAN_PRESENCE,
    NETDATA_WIN_SENSOR_HUMAN_PROXIMITY_METERS,

    // Add only one vector axis here
    NETDATA_WIN_SENSOR_TYPE_DISTANCE_X,
    NETDATA_WIN_SENSOR_ACCELERATION_X_G,

    NETDATA_WIN_SENSOR_LAST_WELL_DEFINED,

    // Remaining axis should be added here
    NETDATA_WIN_SENSOR_TYPE_DISTANCE_Y,
    NETDATA_WIN_SENSOR_TYPE_DISTANCE_Z,
    NETDATA_WIN_SENSOR_ACCELERATION_Y_G,
    NETDATA_WIN_SENSOR_ACCELERATION_Z_G,

    NETDATA_WIN_SENSOR_NEVER_USE_ME,

    // Custom sensors
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_USAGE,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_BOOLEAN_ARRAY,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE1,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE2,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE3,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE4,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE5,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE6,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE7,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE8,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE9,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE10,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE11,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE12,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE13,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE14,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE15,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE16,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE17,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE18,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE19,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE20,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE21,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE22,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE23,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE24,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE25,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE26,
    NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE27
};

REFPROPERTYKEY sensor_keys[] = {
    &SENSOR_DATA_TYPE_TEMPERATURE_CELSIUS,
    &SENSOR_DATA_TYPE_ELECTRICAL_POWER_WATTS,
    &SENSOR_DATA_TYPE_CURRENT_AMPS,
    &SENSOR_DATA_TYPE_RELATIVE_HUMIDITY_PERCENT,
    &SENSOR_DATA_TYPE_LIGHT_LEVEL_LUX,
    &SENSOR_DATA_TYPE_LIGHT_TEMPERATURE_KELVIN,
    &SENSOR_DATA_TYPE_VOLTAGE_VOLTS,
    &SENSOR_DATA_TYPE_RESISTANCE_OHMS,
    &SENSOR_DATA_TYPE_CAPACITANCE_FARAD,
    &SENSOR_DATA_TYPE_INDUCTANCE_HENRY,
    &SENSOR_DATA_TYPE_ATMOSPHERIC_PRESSURE_BAR,
    &SENSOR_DATA_TYPE_LATITUDE_DEGREES,
    &SENSOR_DATA_TYPE_LONGITUDE_DEGREES,
    &SENSOR_DATA_TYPE_FORCE_NEWTONS,
    &SENSOR_DATA_TYPE_GAUGE_PRESSURE_PASCAL,
    &SENSOR_DATA_TYPE_HUMAN_PRESENCE,
    &SENSOR_DATA_TYPE_HUMAN_PROXIMITY_METERS,

    // Add only one vector axis here
    &SENSOR_DATA_TYPE_DISTANCE_X_METERS,
    &SENSOR_DATA_TYPE_ACCELERATION_X_G,

    // Main loop stop
    NULL,

    // Remaining axis should be added here
    &SENSOR_DATA_TYPE_DISTANCE_Y_METERS,
    &SENSOR_DATA_TYPE_DISTANCE_Z_METERS,
    &SENSOR_DATA_TYPE_ACCELERATION_Y_G,
    &SENSOR_DATA_TYPE_ACCELERATION_Z_G,

    // Stop additional
    NULL,

    &SENSOR_DATA_TYPE_CUSTOM_USAGE,
    &SENSOR_DATA_TYPE_CUSTOM_BOOLEAN_ARRAY,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE1,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE2,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE3,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE4,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE5,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE6,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE7,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE8,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE9,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE10,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE11,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE12,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE13,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE14,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE15,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE16,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE17,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE18,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE19,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE20,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE21,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE22,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE23,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE24,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE25,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE26,
    &SENSOR_DATA_TYPE_CUSTOM_VALUE27};

static struct win_sensor_config {
    const char *title;
    const char *units;
    const char *context;
    const char *family;

    int priority;
} configs[] = {
    {
        .title = "Sensor Temperature",
        .units = "Cel",
        .context = "system.hw.sensor.temperature.input",
        .family = "Temperature",
        .priority = NETDATA_CHART_PRIO_SENSORS,
    },
    {
        .title = "Sensor Power",
        .units = "W",
        .context = "system.hw.sensor.power.input",
        .family = "Power",
        .priority = NETDATA_CHART_PRIO_SENSOR_POWER,
    },
    {
        .title = "Sensor Current",
        .units = "A",
        .context = "system.hw.sensor.current.input",
        .family = "Current",
        .priority = NETDATA_CHART_PRIO_SENSOR_CURRENT,
    },
    {
        .title = "Sensor Humidity",
        .units = "%",
        .context = "system.hw.sensor.humidity.input",
        .family = "Humidity",
        .priority = NETDATA_CHART_PRIO_SENSOR_HUMIDITY,
    },
    {
        .title = "Ambient light level",
        .units = "lx",
        .context = "system.hw.sensor.lux.input",
        .family = "illuminance",
        .priority = NETDATA_CHART_PRIO_SENSOR_LUX,
    },
    {
        .title = "Color temperature of light",
        .units = "Cel",
        .context = "system.hw.sensor.color.input",
        .family = "Temperature",
        .priority = NETDATA_CHART_PRIO_SENSOR_TEMPERATURE,
    },
    {
        .title = "Electrical potential",
        .units = "V",
        .context = "system.hw.sensor.voltage.input",
        .family = "Potential",
        .priority = NETDATA_CHART_PRIO_SENSOR_VOLTAGE,
    },
    {
        .title = "Electrical resistence",
        .units = "Ohms",
        .context = "system.hw.sensor.resistance.input",
        .family = "Resistance",
        .priority = NETDATA_CHART_PRIO_SENSOR_RESISTANCE,
    },
    {
        .title = "Electrical capacitance",
        .units = "F",
        .context = "system.hw.sensor.capacitance.input",
        .family = "Capacitance",
        .priority = NETDATA_CHART_PRIO_SENSOR_CAPACITANCE,
    },
    {
        .title = "Electrical inductance",
        .units = "H",
        .context = "system.hw.sensor.inductance.input",
        .family = "Inductance",
        .priority = NETDATA_CHART_PRIO_SENSOR_INDUCTANCE,
    },
    {
        .title = "Ambient atmospheric pressure",
        .units = "Pa",
        .context = "system.hw.sensor.pressure.input",
        .family = "Pressure",
        .priority = NETDATA_CHART_PRIO_SENSOR_AMBIENT_PRESSURE,
    },
    {
        .title = "Geographic latitude",
        .units = "Degrees",
        .context = "system.hw.sensor.latitude.input",
        .family = "Location",
        .priority = NETDATA_CHART_PRIO_SENSOR_LATITUDE,
    },
    {
        .title = "Geographic longitude",
        .units = "Degrees",
        .context = "system.hw.sensor.longitude.input",
        .family = "Location",
        .priority = NETDATA_CHART_PRIO_SENSOR_LONGITUDE,
    },
    {
        .title = "Force",
        .units = "N",
        .context = "system.hw.sensor.force.input",
        .family = "Force",
        .priority = NETDATA_CHART_PRIO_SENSOR_FORCE,
    },
    {
        .title = "Gauge Pressure",
        .units = "Pa",
        .context = "system.hw.sensor.gauge_pressure.input",
        .family = "Pressure",
        .priority = NETDATA_CHART_PRIO_SENSOR_GAUGE_PRESSURE,
    },
    {
        .title = "Human presence",
        .units = "presence",
        .context = "system.hw.sensor.human_presence.input",
        .family = "Presence",
        .priority = NETDATA_CHART_PRIO_SENSOR_HUMAN,
    },
    {
        .title = "Human proximity",
        .units = "m",
        .context = "system.hw.sensor.human_proximity.input",
        .family = "Proximity",
        .priority = NETDATA_CHART_PRIO_SENSOR_PROXIMITY,
    },
    {
        .title = "Distance",
        .units = "m",
        .context = "system.hw.sensor.distance.input",
        .family = "Distance",
        .priority = NETDATA_CHART_PRIO_SENSOR_DISTANCE,
    },
    {
        .title = "Acceleration.",
        .units = "g",
        .context = "system.hw.sensor.acceleration.input",
        .family = "Acceleration",
        .priority = NETDATA_CHART_PRIO_SENSOR_ACCELERATION,
    },
    {
        .title = "Custom Chart",
        .units = "nd",
        .context = "system.hw.sensor.custom",
        .family = "sensors",
        .priority = NETDATA_CHART_PRIO_SENSOR_MIN_CUSTOM,
    }};

struct netdata_sensors_extra_values {
    collected_number value;
    enum netdata_win_sensor_monitored sensor_data_type;
    RRDDIM *rd_value;

    struct netdata_sensors_extra_values *next;
};

struct netdata_sensors_extra_config {
    const char *units;
    const char *title;

    int multiplier;
};

struct sensor_data {
    bool initialized;
    bool first_time;
    bool enabled;
    bool read_ok; // last collection cycle read this sensor's value successfully
    size_t seen_generation; // last enumeration pass that returned this sensor
    enum netdata_win_sensor_monitored sensor_data_type;
    struct win_sensor_config *config;
    struct netdata_sensors_extra_values *values;

    const char *type;
    const char *category;
    const char *name;
    const char *manufacturer;
    const char *model;
    struct netdata_sensors_extra_config *external_config;

    SensorState current_state;

    RRDSET *st_sensor_state;
    RRDDIM *rd_sensor_state[NETDATA_WIN_SENSOR_STATES];

    RRDSET *st_sensor_data;
    RRDDIM *rd_sensor_data_0;
    RRDDIM *rd_sensor_data_1;
    RRDDIM *rd_sensor_data_2;

    // Some sensors are vectors, this means they have three different values (Time is ignored here)
    collected_number current_data_value[NETDATA_WIN_VECTOR_POS];
    NETDATA_DOUBLE mult_factor;
    NETDATA_DOUBLE div_factor;
    NETDATA_DOUBLE add_factor;
};

DICTIONARY *sensors;

// bumped by the sensor thread after each COMPLETED enumeration pass, so
// consumers can tell current sensors from ones that disappeared from the
// Sensor API; guarded by sensors_mutex. not bumped on failed polls - a
// transient API failure freezes the last known state instead of aging it out
static size_t sensors_enum_generation = 0;

static void netdata_sensors_free_extra_values(struct netdata_sensors_extra_values *values)
{
    while (values) {
        struct netdata_sensors_extra_values *next = values->next;
        freez(values);
        values = next;
    }
}

static void netdata_sensor_cleanup(struct sensor_data *sd)
{
    if (sd->st_sensor_state)
        rrdset_is_obsolete___safe_from_collector_thread(sd->st_sensor_state);
    if (sd->st_sensor_data)
        rrdset_is_obsolete___safe_from_collector_thread(sd->st_sensor_data);

    freez((void *)sd->type);
    freez((void *)sd->category);
    freez((void *)sd->name);
    freez((void *)sd->manufacturer);
    freez((void *)sd->model);
    freez(sd->external_config);
    netdata_sensors_free_extra_values(sd->values);

    sd->type = NULL;
    sd->category = NULL;
    sd->name = NULL;
    sd->manufacturer = NULL;
    sd->model = NULL;
    sd->external_config = NULL;
    sd->values = NULL;
}

// Microsoft appends additional data
#define ADDTIONAL_UUID_STR_LEN (UUID_STR_LEN + 17)

static bool netdata_clsid_to_char(char *output, size_t output_len, const GUID *pguid)
{
    if (unlikely(!output))
        return false;

    LPWSTR wguid = NULL;
    HRESULT hr = StringFromCLSID(pguid, &wguid);
    output[0] = '\0';
    if (FAILED(hr) || unlikely(!wguid))
        return false;

    size_t converted = wcstombs(output, wguid, output_len - 1);
    CoTaskMemFree(wguid);

    if (unlikely(converted == (size_t)-1)) {
        output[0] = '\0';
        return false;
    }

    output[converted] = '\0';

    return true;
}

static inline char *netdata_convert_guid_to_string(HRESULT hr, GUID *value)
{
    if (SUCCEEDED(hr)) {
        char cguid[ADDTIONAL_UUID_STR_LEN];
        netdata_clsid_to_char(cguid, ADDTIONAL_UUID_STR_LEN, value);
        return strdupz(cguid);
    }
    return NULL;
}

static inline void netdata_fill_sensor_type(struct sensor_data *sd, ISensor *pSensor)
{
    GUID type = {0};
    HRESULT hr = pSensor->lpVtbl->GetType(pSensor, &type);
    sd->type = netdata_convert_guid_to_string(hr, &type);
}

static inline void netdata_fill_sensor_category(struct sensor_data *sd, ISensor *pSensor)
{
    GUID category = {0};
    HRESULT hr = pSensor->lpVtbl->GetCategory(pSensor, &category);
    sd->category = netdata_convert_guid_to_string(hr, &category);
}

static inline char *netdata_pvar_to_char(const PROPERTYKEY *key, ISensor *pSensor)
{
    PROPVARIANT pv;
    PropVariantInit(&pv);
    HRESULT hr = pSensor->lpVtbl->GetProperty(pSensor, key, &pv);
    if (SUCCEEDED(hr) && pv.vt == VT_LPWSTR) {
        char value[8192];
        size_t len = wcstombs(value, pv.pwszVal, sizeof(value) - 1);
        if (len == (size_t)-1) {
            PropVariantClear(&pv);
            return NULL;
        }
        value[len] = '\0';
        PropVariantClear(&pv);
        return strdupz(value);
    }
    PropVariantClear(&pv);
    return NULL;
}

static void netdata_initialize_sensor_dict(struct sensor_data *sd, ISensor *pSensor)
{
    netdata_fill_sensor_type(sd, pSensor);
    netdata_fill_sensor_category(sd, pSensor);
    sd->name = netdata_pvar_to_char(&SENSOR_PROPERTY_FRIENDLY_NAME, pSensor);
    sd->model = netdata_pvar_to_char(&SENSOR_PROPERTY_MODEL, pSensor);
    sd->manufacturer = netdata_pvar_to_char(&SENSOR_PROPERTY_MANUFACTURER, pSensor);
}

static int netdata_collect_sensor_data(collected_number *value, ISensor *pSensor, REFPROPERTYKEY key, NETDATA_DOUBLE div_factor)
{
    ISensorDataReport *pReport = NULL;
    PROPVARIANT pv = {};
    HRESULT hr;

    hr = pSensor->lpVtbl->GetData(pSensor, &pReport);
    if (SUCCEEDED(hr) && pReport) {
        PropVariantInit(&pv);
        hr = pReport->lpVtbl->GetSensorValue(pReport, key, &pv);
        if (SUCCEEDED(hr)) {
            switch (pv.vt) {
                case VT_UI4:
                    *value = (collected_number)(pv.ulVal * 100);
                    break;
                case VT_R4:
                    *value = (collected_number)(pv.fltVal * div_factor);
                    break;
                case VT_R8:
                    *value = (collected_number)(pv.dblVal * div_factor);
                    break;
                case VT_BOOL:
                    *value = (pv.boolVal == VARIANT_TRUE) ? 100 : 0;
                    break;
                default:
                    goto error_collect_sensor_data;
            }
            pReport->lpVtbl->Release(pReport);
        } else {
            pReport->lpVtbl->Release(pReport);
            goto error_collect_sensor_data;
        }
        PropVariantClear(&pv);
    } else
        goto error_collect_sensor_data;

    return 1;
error_collect_sensor_data:
    if (pv.vt != VT_EMPTY)
        PropVariantClear(&pv);

    *value = 0;
    return 0;
}

static void netdata_sensors_get_data(struct sensor_data *sd, ISensor *pSensor)
{
    for (int i = 0; sensor_keys[i]; i++) {
        if (netdata_collect_sensor_data(&sd->current_data_value[0], pSensor, sensor_keys[i], sd->div_factor)) {
            sd->sensor_data_type = i;
            sd->config = &configs[i];
            sd->enabled = true;
            sd->read_ok = true;

            if (i == NETDATA_WIN_SENSOR_TYPE_DISTANCE_X) {
                netdata_collect_sensor_data(&sd->current_data_value[1],
                                            pSensor,
                                            sensor_keys[NETDATA_WIN_SENSOR_TYPE_DISTANCE_Y],
                                            sd->div_factor);
                netdata_collect_sensor_data(&sd->current_data_value[2],
                                            pSensor,
                                            sensor_keys[NETDATA_WIN_SENSOR_TYPE_DISTANCE_Z],
                                            sd->div_factor);
            } else if (i == NETDATA_WIN_SENSOR_ACCELERATION_X_G) {
                netdata_collect_sensor_data(&sd->current_data_value[1],
                                            pSensor,
                                            sensor_keys[NETDATA_WIN_SENSOR_ACCELERATION_Y_G],
                                            sd->div_factor);
                netdata_collect_sensor_data(&sd->current_data_value[2],
                                            pSensor,
                                            sensor_keys[NETDATA_WIN_SENSOR_ACCELERATION_Z_G],
                                            sd->div_factor);
            } else if (i == NETDATA_WIN_SENSOR_DATA_TYPE_LIGHT_TEMPERATURE) {
                sd->div_factor = 100.0;
                sd->add_factor = -27315.0; // 273.15 * 100.0
            }
            break;
        }
    }

    sd->first_time = false;
}

static void netdata_sensors_get_custom_data(struct sensor_data *sd, ISensor *pSensor)
{
    collected_number current;
    // Last two values have been constant through all collections. One of the values are always negative.
    for (int i = NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE1; i < NETDATA_WIN_SENSOR_TYPE_CUSTOM_VALUE25; i++) {
        if (netdata_collect_sensor_data(&current, pSensor, sensor_keys[i], sd->div_factor)) {
            if (unlikely(!sd->enabled)) {
                sd->sensor_data_type = i;
                sd->config = &configs[NETDATA_WIN_SENSOR_LAST_WELL_DEFINED];
                sd->enabled = true;
                sd->read_ok = true;
                sd->current_data_value[0] = current;
            }  else {
                if (unlikely(!sd->values)) {
                    sd->values = callocz(sizeof(struct netdata_sensors_extra_values), 1);
                    sd->values->sensor_data_type = i;
                    sd->values->value = current;
                } else {
                    struct netdata_sensors_extra_values *move;
                    for (move = sd->values; move->next; move = move->next);
                    move->next = callocz(sizeof(struct netdata_sensors_extra_values), 1);
                    move->next->sensor_data_type = i;
                    move->next->value = current;
                }
            }
        }
    }
}

static struct netdata_sensors_extra_config *netdata_sensors_fill_configuration(const char *name)
{
#define NETDATA_DEFAULT_SENSOR_SECTION "plugin:windows:GetSensors"
    char section_name[CONFIG_MAX_NAME + 1];
    snprintfz(section_name, CONFIG_MAX_NAME, "%s:%s", NETDATA_DEFAULT_SENSOR_SECTION, name);

    const char *units = inicfg_get(&netdata_config, section_name, "units", NULL);
    if (unlikely(!units)) {
        return NULL;
    }

    struct netdata_sensors_extra_config *sec = callocz(sizeof(struct netdata_sensors_extra_config), 1);
    sec->units = units;
    sec->title = inicfg_get(&netdata_config, section_name, "title", NULL);;
    sec->multiplier = (int)inicfg_get_number(&netdata_config, section_name, "multiplier", 1);

    return sec;
}

static void netdata_get_sensors()
{
    ISensorCollection *pSensorCollection = NULL;
    HRESULT hr = pSensorManager->lpVtbl->GetSensorsByCategory(pSensorManager, &SENSOR_CATEGORY_ALL, &pSensorCollection);
    if (FAILED(hr)) {
        return;
    }

    ULONG count = 0;
    hr = pSensorCollection->lpVtbl->GetCount(pSensorCollection, &count);
    if (FAILED(hr)) {
        pSensorCollection->lpVtbl->Release(pSensorCollection);
        return;
    }

    // the same size of windows_shared_buffer
    char thread_values[8192];
    for (ULONG i = 0; i < count; ++i) {
        ISensor *pSensor = NULL;
        hr = pSensorCollection->lpVtbl->GetAt(pSensorCollection, i, &pSensor);
        if (FAILED(hr) || !pSensor) {
            if (pSensor)
                pSensor->lpVtbl->Release(pSensor);
            continue;
        }

        GUID id = {0};
        hr = pSensor->lpVtbl->GetID(pSensor, &id);
        if (FAILED(hr)) {
            pSensor->lpVtbl->Release(pSensor);
            continue;
        }

        if (!netdata_clsid_to_char(thread_values, sizeof(thread_values), &id)) {
            pSensor->lpVtbl->Release(pSensor);
            continue;
        }

        __netdata_mutex_lock(&sensors_mutex);
        struct sensor_data *sd = dictionary_set(sensors, thread_values, NULL, sizeof(*sd));

        // stamped with the NEXT generation: ">= sensors_enum_generation"
        // keeps a sensor alive through the in-flight pass and expires it one
        // completed pass after it disappears from the enumeration
        sd->seen_generation = sensors_enum_generation + 1;

        if (unlikely(!sd->initialized)) {
            netdata_initialize_sensor_dict(sd, pSensor);
            sd->initialized = true;
        }

        sd->current_state = SENSOR_STATE_MIN;
        (void)pSensor->lpVtbl->GetState(pSensor, &sd->current_state);

        if (sd->first_time) {
            netdata_sensors_get_data(sd, pSensor);
            sd->external_config = netdata_sensors_fill_configuration(sd->name);
            if (unlikely(!sd->enabled))
                netdata_sensors_get_custom_data(sd, pSensor);
        } else if (likely(sd->enabled)) {
            // on failure the value is forced to 0 - track validity so the
            // temperature histogram does not count failed reads as 0 degrees
            sd->read_ok = netdata_collect_sensor_data(&sd->current_data_value[0],
                                                      pSensor,
                                                      sensor_keys[sd->sensor_data_type],
                                                      sd->div_factor);
            if (sd->sensor_data_type == NETDATA_WIN_SENSOR_TYPE_DISTANCE_X) {
                netdata_collect_sensor_data(&sd->current_data_value[1],
                                            pSensor,
                                            sensor_keys[NETDATA_WIN_SENSOR_TYPE_DISTANCE_Y],
                                            sd->div_factor);
                netdata_collect_sensor_data(&sd->current_data_value[2],
                                            pSensor,
                                            sensor_keys[NETDATA_WIN_SENSOR_TYPE_DISTANCE_Z],
                                            sd->div_factor);
            } else if (sd->sensor_data_type == NETDATA_WIN_SENSOR_ACCELERATION_X_G) {
                netdata_collect_sensor_data(&sd->current_data_value[1],
                                            pSensor,
                                            sensor_keys[NETDATA_WIN_SENSOR_ACCELERATION_Y_G],
                                            sd->div_factor);
                netdata_collect_sensor_data(&sd->current_data_value[2],
                                            pSensor,
                                            sensor_keys[NETDATA_WIN_SENSOR_ACCELERATION_Z_G],
                                            sd->div_factor);
            }
            if (likely(sd->values)) {
                struct netdata_sensors_extra_values *move;
                for (move = sd->values; move; move = move->next) {
                    netdata_collect_sensor_data(&move->value,
                                                pSensor,
                                                sensor_keys[move->sensor_data_type],
                                                sd->div_factor);
                }
            }
        }
        __netdata_mutex_unlock(&sensors_mutex);

        pSensor->lpVtbl->Release(pSensor);
    }

    __netdata_mutex_lock(&sensors_mutex);
    sensors_enum_generation++;
    __netdata_mutex_unlock(&sensors_mutex);

    pSensorCollection->lpVtbl->Release(pSensorCollection);
}

static void netdata_sensors_monitor(void *ptr __maybe_unused)
{
    // Initialize COM for this thread - sensor thread only needs COM for Sensor API, not WMI
    HRESULT hr = CoInitializeEx(NULL, COINIT_MULTITHREADED);
    bool com_initialized = SUCCEEDED(hr);

    // RPC_E_CHANGED_MODE means COM was already initialized in a different mode (e.g., COINIT_APARTMENTTHREADED)
    // In this case, COM is available but we didn't increment the reference count
    if (FAILED(hr) && hr != RPC_E_CHANGED_MODE) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "Sensor thread: cannot initialize COM interface (error 0x%lX)", (unsigned long)hr);
        goto done;
    }

    // Create sensor manager instance for this thread
    hr = CoCreateInstance(
        &CLSID_SensorManager, NULL, CLSCTX_INPROC_SERVER, &IID_ISensorManager, (void **)&pSensorManager);
    if (FAILED(hr)) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "Sensor thread: cannot create ISensorManager (error 0x%lX)", (unsigned long)hr);
        goto done;
    }

    heartbeat_t hb;
    heartbeat_init(&hb, USEC_PER_SEC);

    while (service_running(SERVICE_COLLECTORS)) {
        (void)heartbeat_next(&hb);

        if (unlikely(!service_running(SERVICE_COLLECTORS)))
            break;

        netdata_get_sensors();
    }

done:
    // Thread cleanup - release sensor manager and uninitialize COM
    if (pSensorManager) {
        pSensorManager->lpVtbl->Release(pSensorManager);
        pSensorManager = NULL;
    }

    // Only uninitialize if we successfully initialized COM ourselves
    if (com_initialized)
        CoUninitialize();

    InterlockedExchange(&sensors_thread_finished, 1);
}

static void dict_sensor_insert(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct sensor_data *sd = value;

    sd->first_time = true;
    sd->sensor_data_type = 0;
    sd->config = NULL;
    sd->mult_factor = 1.0;
    sd->div_factor = 100.0;
    sd->add_factor = 0.0;
}

static void dict_sensor_delete(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    struct sensor_data *sd = value;
    netdata_sensor_cleanup(sd);
}

static int initialize(int update_every)
{
    // Note: COM and Sensor API initialization is now done in the sensor thread
    // (netdata_sensors_monitor) because COM must be initialized per-thread.
    // The sensor thread owns the pSensorManager instance and handles its cleanup.

    if (unlikely(__netdata_mutex_init(&sensors_mutex)))
        return -1;

    sensors = dictionary_create_advanced(
        DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE, NULL, sizeof(struct sensor_data));
    dictionary_register_insert_callback(sensors, dict_sensor_insert, NULL);
    dictionary_register_delete_callback(sensors, dict_sensor_delete, NULL);

    InterlockedExchange(&sensors_thread_finished, 0);
    sensors_thread_update =
        nd_thread_create("sensors_upd", NETDATA_THREAD_OPTION_DEFAULT, netdata_sensors_monitor, &update_every);
    if (!sensors_thread_update)
        InterlockedExchange(&sensors_thread_finished, 1);

    return 0;
}

static void sensors_states_chart(struct sensor_data *sd, int update_every)
{
    if (!sd->st_sensor_state) {
        char id[RRD_ID_LENGTH_MAX + 1];
        snprintfz(id, RRD_ID_LENGTH_MAX, "%s_state", sd->name);
        netdata_fix_chart_name(id);
        sd->st_sensor_state = rrdset_create_localhost(
            "sensors",
            id,
            NULL,
            "sensors",
            "system.hw.sensor.state",
            "Current sensor state.",
            "status",
            PLUGIN_WINDOWS_NAME,
            "GetSensors",
            69999,
            update_every,
            RRDSET_TYPE_LINE);

        rrdlabels_add(sd->st_sensor_state->rrdlabels, "label", sd->name, RRDLABEL_SRC_AUTO);
        rrdlabels_add(sd->st_sensor_state->rrdlabels, "manufacturer", sd->manufacturer, RRDLABEL_SRC_AUTO);
        rrdlabels_add(sd->st_sensor_state->rrdlabels, "model", sd->model, RRDLABEL_SRC_AUTO);

        sd->rd_sensor_state[0] = rrddim_add(sd->st_sensor_state, "ready", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        sd->rd_sensor_state[1] = rrddim_add(sd->st_sensor_state, "not_available", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        sd->rd_sensor_state[2] = rrddim_add(sd->st_sensor_state, "no_data", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        sd->rd_sensor_state[3] = rrddim_add(sd->st_sensor_state, "initializing", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        sd->rd_sensor_state[4] = rrddim_add(sd->st_sensor_state, "access_denied", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        sd->rd_sensor_state[5] = rrddim_add(sd->st_sensor_state, "error", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    }
}

static inline void sensors_state_chart_loop(struct sensor_data *sd, int update_every)
{
    sensors_states_chart(sd, update_every);
    collected_number set_value = (collected_number)sd->current_state;
    for (collected_number i = 0; i < NETDATA_WIN_SENSOR_STATES; i++) {
        rrddim_set_by_pointer(sd->st_sensor_state, sd->rd_sensor_state[i], i == set_value);
    }
    rrdset_done(sd->st_sensor_state);
}

static inline RRDDIM *netdata_add_sensor_dimension(struct sensor_data *sd, char *label, int mult_factor)
{
    return rrddim_add(
        sd->st_sensor_data,
        label,
        NULL,
        (collected_number)mult_factor,
        (collected_number)sd->div_factor,
        RRD_ALGORITHM_ABSOLUTE);
}

static inline void netdata_state_chart_set_value(RRDDIM *dim, struct sensor_data *sd, int value_idx)
{
    collected_number value = sd->current_data_value[value_idx] + (collected_number)sd->add_factor;
    rrddim_set_by_pointer(sd->st_sensor_data, dim, value);
}

static void sensors_data_chart(struct sensor_data *sd, int update_every)
{
    if (!sd->st_sensor_data) {
        char id[RRD_ID_LENGTH_MAX + 1];
        char ctx[RRD_ID_LENGTH_MAX + 1];
        int priority = sd->config->priority;

        snprintfz(id, RRD_ID_LENGTH_MAX, "sensors.%s_input", sd->name);
        netdata_fix_chart_name(id);
        struct netdata_sensors_extra_config *cfg = sd->external_config;
        if (sd->sensor_data_type > NETDATA_WIN_SENSOR_TYPE_CUSTOM_USAGE) {
            static int min_custom = NETDATA_CHART_PRIO_SENSOR_MIN_CUSTOM;
            static int custom_input = 1;

            snprintfz(ctx, RRD_ID_LENGTH_MAX, "%s%d.input", sd->config->context, custom_input++);
            priority = min_custom++;
        } else {
            ctx[0] = '\0';
        }
        sd->st_sensor_data = rrdset_create_localhost(
            "sensors",
            id,
            NULL,
            sd->config->family,
            (unlikely(!ctx[0])) ? sd->config->context: ctx,
            (cfg && cfg->title) ? cfg->title : sd->config->title,
            (cfg && cfg->units) ? cfg->units : sd->config->units,
            PLUGIN_WINDOWS_NAME,
            "GetSensors",
            priority,
            update_every,
            RRDSET_TYPE_LINE);

        rrdlabels_add(sd->st_sensor_data->rrdlabels, "label", sd->name, RRDLABEL_SRC_AUTO);
        rrdlabels_add(sd->st_sensor_data->rrdlabels, "manufacturer", sd->manufacturer, RRDLABEL_SRC_AUTO);
        rrdlabels_add(sd->st_sensor_data->rrdlabels, "model", sd->model, RRDLABEL_SRC_AUTO);

        if (sd->sensor_data_type != NETDATA_WIN_SENSOR_TYPE_DISTANCE_X &&
            sd->sensor_data_type != NETDATA_WIN_SENSOR_ACCELERATION_X_G) {
            sd->rd_sensor_data_0 = netdata_add_sensor_dimension(sd,
                                                                (unlikely(!ctx[0])) ? "input" : "input0",
                                                                (cfg) ? cfg->multiplier : sd->mult_factor);
            if (likely(sd->values)) {
                int i;
                struct netdata_sensors_extra_values *move;
                for (move = sd->values, i = 1; move; move = move->next, i++) {
                    snprintfz(id, RRD_ID_LENGTH_MAX, "input%d", i);
                    move->rd_value = netdata_add_sensor_dimension(sd, id, (cfg) ? cfg->multiplier : sd->mult_factor);
                }
            }
        } else {
            sd->rd_sensor_data_0 =
                netdata_add_sensor_dimension(sd, "inputX", (cfg) ? cfg->multiplier : sd->mult_factor);
            sd->rd_sensor_data_1 =
                netdata_add_sensor_dimension(sd, "inputY", (cfg) ? cfg->multiplier : sd->mult_factor);
            sd->rd_sensor_data_2 =
                netdata_add_sensor_dimension(sd, "inputZ", (cfg) ? cfg->multiplier : sd->mult_factor);
        }
    }

    netdata_state_chart_set_value(sd->rd_sensor_data_0, sd, 0);
    if (sd->sensor_data_type == NETDATA_WIN_SENSOR_TYPE_DISTANCE_X ||
        sd->sensor_data_type == NETDATA_WIN_SENSOR_ACCELERATION_X_G) {
        netdata_state_chart_set_value(sd->rd_sensor_data_1, sd, 1);
        netdata_state_chart_set_value(sd->rd_sensor_data_2, sd, 2);
    } else if (likely(sd->values)) {
        struct netdata_sensors_extra_values *move;
        for (move = sd->values; move; move = move->next) {
            rrddim_set_by_pointer(sd->st_sensor_data, move->rd_value, move->value);
        }
    }
    rrdset_done(sd->st_sensor_data);
}

// cross-OS temperature histogram - contract in common-contexts/hw-sensors.h
static HW_SENSORS_TEMPERATURE_HISTOGRAM sensors_temperature_histogram = {0};

static int dict_sensors_charts_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused)
{
    int *update_every = data;
    struct sensor_data *sd = value;

    if (unlikely(!sd->name))
        return 1;

    sensors_state_chart_loop(sd, *update_every);

    if (unlikely(!sd->enabled))
        return 1;

    sensors_data_chart(sd, *update_every);

    if (sd->sensor_data_type == NETDATA_WIN_SENSOR_CELSIUS && sd->div_factor > 0 && sd->read_ok &&
        sd->seen_generation >= sensors_enum_generation) {
        // same value math as the per-sensor chart dimensions, including the
        // external-config multiplier override
        NETDATA_DOUBLE celsius =
            (((NETDATA_DOUBLE)sd->current_data_value[0] + sd->add_factor) *
             (sd->external_config ? (NETDATA_DOUBLE)sd->external_config->multiplier : sd->mult_factor)) /
            sd->div_factor;

        if (isfinite(celsius))
            hw_sensors_temperature_histogram_add(&sensors_temperature_histogram, celsius);
    }

    return 1;
}

int do_GetSensors(int update_every, usec_t dt __maybe_unused)
{
    static bool initialized = false;
    if (unlikely(!initialized)) {
        if (likely(initialize(update_every))) {
            return -1;
        }

        initialized = true;
    }

    __netdata_mutex_lock(&sensors_mutex);
    hw_sensors_temperature_histogram_reset(&sensors_temperature_histogram);
    dictionary_sorted_walkthrough_read(sensors, dict_sensors_charts_cb, &update_every);
    common_hw_sensors_temperature_histogram(
        &sensors_temperature_histogram, update_every, "windows.plugin", "GetSensors");
    __netdata_mutex_unlock(&sensors_mutex);
    return 0;
}

void do_Sensors_cleanup()
{
    if (sensors_thread_update) {
        int join_result = nd_thread_join(sensors_thread_update);
        sensors_thread_update = NULL;

        if (join_result) {
            nd_log_daemon(NDLP_ERR, "Failed to join sensors thread update");

            size_t retries = 0;
            while (!InterlockedCompareExchange(&sensors_thread_finished, 1, 1) &&
                   retries < (size_t)SENSORS_THREAD_JOIN_FALLBACK_WAIT_MS) {
                Sleep(1);
                retries++;
            }

            if (!InterlockedCompareExchange(&sensors_thread_finished, 1, 1))
                return;
        }
    } else if (sensors && !InterlockedCompareExchange(&sensors_thread_finished, 1, 1)) {
        return;
    }

    if (!sensors)
        return;

    // retire the histogram chart like the per-sensor charts the dictionary
    // destructor obsoletes below, and forget its state for a future lifecycle
    if (sensors_temperature_histogram.st) {
        rrdset_is_obsolete___safe_from_collector_thread(sensors_temperature_histogram.st);
        memset(&sensors_temperature_histogram, 0, sizeof(sensors_temperature_histogram));
    }

    // destroy the mutex last, in case a future dictionary delete callback
    // ever needs it (today none does; the sensor thread is already joined)
    dictionary_destroy(sensors);
    sensors = NULL;
    __netdata_mutex_destroy(&sensors_mutex);
    // Note: pSensorManager is owned and cleaned up by the sensor thread itself
    // No additional cleanup needed here since the thread has already released resources
}
