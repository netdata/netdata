// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin

package main

import (
	"errors"

	"github.com/open-telemetry/opentelemetry-collector-contrib/extension/storage/filestorage"
	"github.com/open-telemetry/opentelemetry-collector-contrib/processor/k8sattributesprocessor"
	"github.com/open-telemetry/opentelemetry-collector-contrib/processor/transformprocessor"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/filelogreceiver"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/syslogreceiver"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/exporter/otlpexporter"
	"go.opentelemetry.io/collector/otelcol"
	"go.opentelemetry.io/collector/service/telemetry/otelconftelemetry"
)

func collectorFactories() (otelcol.Factories, error) {
	fileLog := filelogreceiver.NewFactory()
	syslog := syslogreceiver.NewFactory()
	k8sAttributes := k8sattributesprocessor.NewFactory()
	transform := transformprocessor.NewFactory()
	fileStorage := filestorage.NewFactory()
	otlp := otlpexporter.NewFactory()

	receivers, receiverErr := otelcol.MakeFactoryMap(fileLog, syslog)
	processors, processorErr := otelcol.MakeFactoryMap(k8sAttributes, transform)
	extensions, extensionErr := otelcol.MakeFactoryMap(fileStorage)
	exporters, exporterErr := otelcol.MakeFactoryMap(otlp)

	const contrib = "github.com/open-telemetry/opentelemetry-collector-contrib/"
	return otelcol.Factories{
		Receivers:  receivers,
		Processors: processors,
		Extensions: extensions,
		Exporters:  exporters,
		Telemetry:  otelconftelemetry.NewFactory(),
		ReceiverModules: map[component.Type]string{
			fileLog.Type(): contrib + "receiver/filelogreceiver",
			syslog.Type():  contrib + "receiver/syslogreceiver",
		},
		ProcessorModules: map[component.Type]string{
			k8sAttributes.Type(): contrib + "processor/k8sattributesprocessor",
			transform.Type():     contrib + "processor/transformprocessor",
		},
		ExtensionModules: map[component.Type]string{
			fileStorage.Type(): contrib + "extension/storage/filestorage",
		},
		ExporterModules: map[component.Type]string{
			otlp.Type(): "go.opentelemetry.io/collector/exporter/otlpexporter",
		},
	}, errors.Join(receiverErr, processorErr, extensionErr, exporterErr)
}
