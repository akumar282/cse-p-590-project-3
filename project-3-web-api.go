package main

import (
	"github.com/aws/jsii-runtime-go"

	"github.com/aws/aws-cdk-go/awscdk/v2"
	apigateway "github.com/aws/aws-cdk-go/awscdk/v2/awsapigateway"
	ec2 "github.com/aws/aws-cdk-go/awscdk/v2/awsec2"
	eks "github.com/aws/aws-cdk-go/awscdk/v2/awseksv2"
	awslambda "github.com/aws/aws-cdk-go/awscdk/v2/awslambda"
	"github.com/aws/constructs-go/constructs/v10"
)

type InventoryStackProps struct {
	awscdk.StackProps
}

func NewInventoryStack(scope constructs.Construct, id string, props *InventoryStackProps) awscdk.Stack {
	var sprops awscdk.StackProps
	if props != nil {
		sprops = props.StackProps
	}

	stack := awscdk.NewStack(scope, &id, &sprops)

	// Core network shared by EKS and managed data services.
	vpc := ec2.NewVpc(stack, jsii.String("InventoryVpc"), &ec2.VpcProps{
		MaxAzs:      jsii.Number(2),
		NatGateways: jsii.Number(1),
	})

	appSG := ec2.NewSecurityGroup(stack, jsii.String("AppSg"), &ec2.SecurityGroupProps{
		Vpc:              vpc,
		AllowAllOutbound: jsii.Bool(true),
		Description:      jsii.String("EKS app traffic"),
	})

	dataSG := ec2.NewSecurityGroup(stack, jsii.String("DataSg"), &ec2.SecurityGroupProps{
		Vpc:              vpc,
		AllowAllOutbound: jsii.Bool(true),
		Description:      jsii.String("Managed data services"),
	})

	dataSG.AddIngressRule(appSG, ec2.Port_Tcp(jsii.Number(5432)), jsii.String("App to Aurora PostgreSQL"), jsii.Bool(false))
	dataSG.AddIngressRule(appSG, ec2.Port_Tcp(jsii.Number(6379)), jsii.String("App to Valkey"), jsii.Bool(false))
	dataSG.AddIngressRule(appSG, ec2.Port_Tcp(jsii.Number(5671)), jsii.String("App to AmazonMQ TLS"), jsii.Bool(false))

	kubectlLayerArn := awscdk.NewCfnParameter(stack, jsii.String("KubectlLayerArn"), &awscdk.CfnParameterProps{
		Type:        jsii.String("String"),
		Description: jsii.String("Lambda layer ARN containing kubectl+helm for Kubernetes 1.31."),
	})
	kubectlLayer := awslambda.LayerVersion_FromLayerVersionArn(
		stack,
		jsii.String("ImportedKubectlLayer"),
		kubectlLayerArn.ValueAsString(),
	)

	cluster := eks.NewCluster(stack, jsii.String("InventoryEksCluster"), &eks.ClusterProps{
		Vpc:                                     vpc,
		DefaultCapacityType:                     eks.DefaultCapacityType_NODEGROUP,
		DefaultCapacity:                         jsii.Number(2),
		Version:                                 eks.KubernetesVersion_V1_31(),
		KubectlProviderOptions:                  &eks.KubectlProviderOptions{KubectlLayer: kubectlLayer},
		EndpointAccess:                          eks.EndpointAccess_PUBLIC_AND_PRIVATE(),
		ClusterName:                             jsii.String("inventory-eks"),
		BootstrapClusterCreatorAdminPermissions: jsii.Bool(true),
	})

	// Externalized production credentials/endpoints.
	dbUser := awscdk.NewCfnParameter(stack, jsii.String("DbUsername"), &awscdk.CfnParameterProps{Type: jsii.String("String"), Default: jsii.String("inventory_app")})
	dbPassword := awscdk.NewCfnParameter(stack, jsii.String("DbPassword"), &awscdk.CfnParameterProps{Type: jsii.String("String"), NoEcho: jsii.Bool(true)})
	mqUser := awscdk.NewCfnParameter(stack, jsii.String("MqUsername"), &awscdk.CfnParameterProps{Type: jsii.String("String"), Default: jsii.String("inventory")})
	mqPassword := awscdk.NewCfnParameter(stack, jsii.String("MqPassword"), &awscdk.CfnParameterProps{Type: jsii.String("String"), NoEcho: jsii.Bool(true)})
	orderIntakeBackendURL := awscdk.NewCfnParameter(stack, jsii.String("OrderIntakeBackendUrl"), &awscdk.CfnParameterProps{
		Type:        jsii.String("String"),
		Description: jsii.String("Order intake backend URL, e.g. http://<ingress-host>/orders"),
		Default:     jsii.String("http://replace-with-order-service/orders"),
	})

	privateSubnetIDs := extractSubnetIDs(vpc.SelectSubnets(&ec2.SubnetSelection{SubnetType: ec2.SubnetType_PRIVATE_WITH_EGRESS}).Subnets)

	rdsSubnetGroup := awscdk.NewCfnResource(stack, jsii.String("InventoryRdsSubnetGroup"), &awscdk.CfnResourceProps{
		Type: jsii.String("AWS::RDS::DBSubnetGroup"),
		Properties: &map[string]interface{}{
			"DBSubnetGroupDescription": "Subnets for inventory aurora cluster",
			"SubnetIds":                privateSubnetIDs,
		},
	})

	rdsCluster := awscdk.NewCfnResource(stack, jsii.String("InventoryAuroraCluster"), &awscdk.CfnResourceProps{
		Type: jsii.String("AWS::RDS::DBCluster"),
		Properties: &map[string]interface{}{
			"Engine":              "aurora-postgresql",
			"EngineVersion":       "16.2",
			"DatabaseName":        "inventory",
			"MasterUsername":      dbUser.ValueAsString(),
			"MasterUserPassword":  dbPassword.ValueAsString(),
			"DBSubnetGroupName":   awscdk.Token_AsString(rdsSubnetGroup.GetAtt(jsii.String("DBSubnetGroupName"), awscdk.ResolutionTypeHint_STRING), nil),
			"VpcSecurityGroupIds": []string{*dataSG.SecurityGroupId()},
		},
	})

	awscdk.NewCfnResource(stack, jsii.String("InventoryAuroraInstance"), &awscdk.CfnResourceProps{
		Type: jsii.String("AWS::RDS::DBInstance"),
		Properties: &map[string]interface{}{
			"DBClusterIdentifier": awscdk.Token_AsString(rdsCluster.GetAtt(jsii.String("DBClusterIdentifier"), awscdk.ResolutionTypeHint_STRING), nil),
			"DBInstanceClass":     "db.t4g.medium",
			"Engine":              "aurora-postgresql",
		},
	})

	valkey := awscdk.NewCfnResource(stack, jsii.String("InventoryValkey"), &awscdk.CfnResourceProps{
		Type: jsii.String("AWS::ElastiCache::ServerlessCache"),
		Properties: &map[string]interface{}{
			"ServerlessCacheName": "inventory-valkey",
			"Engine":              "valkey",
			"SubnetIds":           privateSubnetIDs,
			"SecurityGroupIds":    []string{*dataSG.SecurityGroupId()},
		},
	})

	mqBroker := awscdk.NewCfnResource(stack, jsii.String("InventoryAmazonMq"), &awscdk.CfnResourceProps{
		Type: jsii.String("AWS::AmazonMQ::Broker"),
		Properties: &map[string]interface{}{
			"AutoMinorVersionUpgrade": true,
			"BrokerName":              "inventory-rabbit",
			"DeploymentMode":          "SINGLE_INSTANCE",
			"EngineType":              "RABBITMQ",
			"EngineVersion":           "3.13",
			"HostInstanceType":        "mq.t3.micro",
			"PubliclyAccessible":      false,
			"SecurityGroups":          []string{*dataSG.SecurityGroupId()},
			"SubnetIds":               privateSubnetIDs,
			"Users": []map[string]interface{}{
				{
					"Username": mqUser.ValueAsString(),
					"Password": mqPassword.ValueAsString(),
				},
			},
		},
	})

	cluster.AddManifest(jsii.String("InventoryNamespace"), &map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]interface{}{
			"name": "inventory",
		},
	})

	cluster.AddManifest(jsii.String("FluentBitSidecarConfig"), &map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]interface{}{
			"name":      "fluent-bit-sidecar-config",
			"namespace": "inventory",
		},
		"data": map[string]interface{}{
			"fluent-bit.conf": `[SERVICE]
			Flush        1
			Daemon       Off
			Log_Level    info
		[INPUT]
			Name              tail
			Path              ${LOG_PATH}
			Tag               app.logs
			Refresh_Interval  5
			Read_From_Head    true
		[FILTER]
			Name   record_modifier
			Match  app.logs
			Record service ${SERVICE_NAME}
		[OUTPUT]
			Name        loki
			Match       app.logs
			Host        loki.inventory.svc.cluster.local
			Port        3100
			Labels      service=${SERVICE_NAME},namespace=inventory
			Line_Format json`,
		},
	})

	cluster.AddManifest(jsii.String("InventoryExternalDepsSecret"), &map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]interface{}{
			"name":      "inventory-external-deps",
			"namespace": "inventory",
		},
		"type": "Opaque",
		"stringData": map[string]interface{}{
			"amqp-url":    awscdk.Token_AsString(mqBroker.GetAtt(jsii.String("AmqpEndpoints.0"), awscdk.ResolutionTypeHint_STRING), nil),
			"db-host":     awscdk.Token_AsString(rdsCluster.GetAtt(jsii.String("Endpoint.Address"), awscdk.ResolutionTypeHint_STRING), nil),
			"db-port":     awscdk.Token_AsString(rdsCluster.GetAtt(jsii.String("Endpoint.Port"), awscdk.ResolutionTypeHint_STRING), nil),
			"db-user":     dbUser.ValueAsString(),
			"db-password": dbPassword.ValueAsString(),
			"db-name":     "inventory",
			"redis-host":  awscdk.Token_AsString(valkey.GetAtt(jsii.String("Endpoint.Address"), awscdk.ResolutionTypeHint_STRING), nil),
			"redis-port":  awscdk.Token_AsString(valkey.GetAtt(jsii.String("Endpoint.Port"), awscdk.ResolutionTypeHint_STRING), nil),
			"loki-url":    "http://loki.inventory.svc.cluster.local:3100/loki/api/v1/push",
		},
	})

	orderDeployment := sidecarDeploymentManifest(
		"order-service",
		"your-registry/order-service:latest",
		8081,
		[]map[string]interface{}{
			{"name": "PORT", "value": "8081"},
			{"name": "LOG_PATH", "value": "/logs/order-service.log"},
			{"name": "RABBITMQ_EXCHANGE", "value": "orders.direct"},
			{"name": "ORDER_QUEUE_ROUTING_KEY", "value": "order.message"},
			{"name": "RABBITMQ_URL", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "inventory-external-deps", "key": "amqp-url"}}},
		},
	)
	orderService := sidecarServiceManifest("order-service", 8081)
	cluster.AddManifest(jsii.String("OrderServiceWithSidecar"), &orderDeployment, &orderService)

	queueDeployment := sidecarDeploymentManifest(
		"order-queue-service",
		"your-registry/order-queue-service:latest",
		8082,
		[]map[string]interface{}{
			{"name": "PORT", "value": "8082"},
			{"name": "LOG_PATH", "value": "/logs/order-queue-service.log"},
			{"name": "RABBITMQ_EXCHANGE", "value": "orders.direct"},
			{"name": "ORDER_QUEUE_NAME", "value": "order.queue"},
			{"name": "ORDER_QUEUE_ROUTING_KEY", "value": "order.message"},
			{"name": "ORDER_DLQ_NAME", "value": "order.dlq"},
			{"name": "ORDER_DLQ_ROUTING_KEY", "value": "order.failed"},
			{"name": "ORDER_RESULT_QUEUE_NAME", "value": "order-result-notification.queue"},
			{"name": "ORDER_RESULT_ROUTING_KEY", "value": "order.result"},
			{"name": "RABBITMQ_URL", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "inventory-external-deps", "key": "amqp-url"}}},
			{"name": "DB_HOST", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "inventory-external-deps", "key": "db-host"}}},
			{"name": "DB_PORT", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "inventory-external-deps", "key": "db-port"}}},
			{"name": "REDIS_HOST", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "inventory-external-deps", "key": "redis-host"}}},
			{"name": "REDIS_PORT", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "inventory-external-deps", "key": "redis-port"}}},
		},
	)
	queueService := sidecarServiceManifest("order-queue-service", 8082)
	cluster.AddManifest(jsii.String("OrderQueueServiceWithSidecar"), &queueDeployment, &queueService)

	placerDeployment := sidecarDeploymentManifest(
		"order-placer-service",
		"your-registry/order-placer-service:latest",
		8084,
		[]map[string]interface{}{
			{"name": "PORT", "value": "8084"},
			{"name": "LOG_PATH", "value": "/logs/order-placer-service.log"},
			{"name": "RABBITMQ_EXCHANGE", "value": "orders.direct"},
			{"name": "ORDER_QUEUE_NAME", "value": "order.queue"},
			{"name": "ORDER_DLQ_ROUTING_KEY", "value": "order.failed"},
			{"name": "ORDER_RESULT_QUEUE_NAME", "value": "order-result-notification.queue"},
			{"name": "ORDER_RESULT_ROUTING_KEY", "value": "order.result"},
			{"name": "CONSUMER_COUNT", "value": "3"},
			{"name": "PREFETCH_COUNT", "value": "1"},
			{"name": "RABBITMQ_URL", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "inventory-external-deps", "key": "amqp-url"}}},
			{"name": "DB_HOST", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "inventory-external-deps", "key": "db-host"}}},
			{"name": "DB_PORT", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "inventory-external-deps", "key": "db-port"}}},
			{"name": "DB_USER", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "inventory-external-deps", "key": "db-user"}}},
			{"name": "DB_PASSWORD", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "inventory-external-deps", "key": "db-password"}}},
			{"name": "DB_NAME", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "inventory-external-deps", "key": "db-name"}}},
			{"name": "REDIS_HOST", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "inventory-external-deps", "key": "redis-host"}}},
			{"name": "REDIS_PORT", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "inventory-external-deps", "key": "redis-port"}}},
		},
	)
	placerService := sidecarServiceManifest("order-placer-service", 8084)
	cluster.AddManifest(jsii.String("OrderPlacerServiceWithSidecar"), &placerDeployment, &placerService)

	emailDeployment := sidecarDeploymentManifest(
		"order-email-service",
		"your-registry/order-email-service:latest",
		8085,
		[]map[string]interface{}{
			{"name": "PORT", "value": "8085"},
			{"name": "LOG_PATH", "value": "/logs/order-email-service.log"},
			{"name": "RABBITMQ_EXCHANGE", "value": "orders.direct"},
			{"name": "ORDER_DLQ_NAME", "value": "order.dlq"},
			{"name": "ORDER_DLQ_ROUTING_KEY", "value": "order.failed"},
			{"name": "CONSUMER_COUNT", "value": "1"},
			{"name": "PREFETCH_COUNT", "value": "5"},
			{"name": "RABBITMQ_URL", "valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "inventory-external-deps", "key": "amqp-url"}}},
		},
	)
	emailService := sidecarServiceManifest("order-email-service", 8085)
	cluster.AddManifest(jsii.String("OrderEmailServiceWithSidecar"), &emailDeployment, &emailService)

	// Public API Gateway for order intake.
	orderIntakeAPI := apigateway.NewRestApi(stack, jsii.String("OrderIntakeApi"), &apigateway.RestApiProps{
		RestApiName: jsii.String("InventoryOrderIntakeApi"),
		Description: jsii.String("Order intake API (POST /orders)."),
	})
	ordersResource := orderIntakeAPI.Root().AddResource(jsii.String("orders"), nil)
	ordersProxy := apigateway.NewHttpIntegration(orderIntakeBackendURL.ValueAsString(), &apigateway.HttpIntegrationProps{
		HttpMethod: jsii.String("POST"),
		Proxy:      jsii.Bool(true),
	})
	ordersResource.AddMethod(jsii.String("POST"), ordersProxy, nil)

	awscdk.NewCfnOutput(stack, jsii.String("EksClusterName"), &awscdk.CfnOutputProps{Value: cluster.ClusterName()})
	awscdk.NewCfnOutput(stack, jsii.String("AuroraEndpoint"), &awscdk.CfnOutputProps{Value: awscdk.Token_AsString(rdsCluster.GetAtt(jsii.String("Endpoint.Address"), awscdk.ResolutionTypeHint_STRING), nil)})
	awscdk.NewCfnOutput(stack, jsii.String("ValkeyEndpoint"), &awscdk.CfnOutputProps{Value: awscdk.Token_AsString(valkey.GetAtt(jsii.String("Endpoint.Address"), awscdk.ResolutionTypeHint_STRING), nil)})
	awscdk.NewCfnOutput(stack, jsii.String("AmazonMqEndpoint"), &awscdk.CfnOutputProps{Value: awscdk.Token_AsString(mqBroker.GetAtt(jsii.String("AmqpEndpoints.0"), awscdk.ResolutionTypeHint_STRING), nil)})
	awscdk.NewCfnOutput(stack, jsii.String("OrderIntakeApiBaseUrl"), &awscdk.CfnOutputProps{Value: orderIntakeAPI.Url()})
	awscdk.NewCfnOutput(stack, jsii.String("OrderIntakeApiOrdersPath"), &awscdk.CfnOutputProps{Value: jsii.String(*orderIntakeAPI.Url() + "orders")})

	return stack
}

func extractSubnetIDs(subnets *[]ec2.ISubnet) []string {
	ids := make([]string, 0)
	if subnets == nil {
		return ids
	}
	for _, subnet := range *subnets {
		ids = append(ids, *subnet.SubnetId())
	}
	return ids
}

func sidecarDeploymentManifest(name string, image string, port float64, env []map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": "inventory",
		},
		"spec": map[string]interface{}{
			"replicas": 2,
			"selector": map[string]interface{}{"matchLabels": map[string]interface{}{"app": name}},
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{"labels": map[string]interface{}{"app": name}},
				"spec": map[string]interface{}{
					"containers": []map[string]interface{}{
						{
							"name":  name,
							"image": image,
							"ports": []map[string]interface{}{{"containerPort": port}},
							"env":   env,
							"volumeMounts": []map[string]interface{}{
								{"name": "service-logs", "mountPath": "/logs"},
							},
							"readinessProbe": map[string]interface{}{
								"httpGet":             map[string]interface{}{"path": "/healthz", "port": port},
								"initialDelaySeconds": 5,
								"periodSeconds":       10,
							},
							"livenessProbe": map[string]interface{}{
								"httpGet":             map[string]interface{}{"path": "/healthz", "port": port},
								"initialDelaySeconds": 15,
								"periodSeconds":       20,
							},
						},
						{
							"name":  "fluent-bit",
							"image": "fluent/fluent-bit:2.2",
							"env": []map[string]interface{}{
								{"name": "SERVICE_NAME", "value": name},
								{"name": "LOG_PATH", "value": "/logs/*.log"},
							},
							"command": []string{"/fluent-bit/bin/fluent-bit", "-c", "/fluent-bit/etc/fluent-bit.conf"},
							"volumeMounts": []map[string]interface{}{
								{"name": "service-logs", "mountPath": "/logs"},
								{"name": "fluent-bit-config", "mountPath": "/fluent-bit/etc"},
							},
						},
					},
					"volumes": []map[string]interface{}{
						{"name": "service-logs", "emptyDir": map[string]interface{}{}},
						{
							"name": "fluent-bit-config",
							"configMap": map[string]interface{}{
								"name": "fluent-bit-sidecar-config",
							},
						},
					},
				},
			},
		},
	}
}

func sidecarServiceManifest(name string, port float64) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": "inventory",
		},
		"spec": map[string]interface{}{
			"selector": map[string]interface{}{"app": name},
			"ports":    []map[string]interface{}{{"name": "http", "port": port, "targetPort": port}},
		},
	}
}

func main() {
	defer jsii.Close()

	app := awscdk.NewApp(nil)

	NewInventoryStack(app, "Project3WebApiStack", &InventoryStackProps{
		awscdk.StackProps{
			Env: env(),
		},
	})

	app.Synth(nil)
}

func env() *awscdk.Environment {
	return nil
}
