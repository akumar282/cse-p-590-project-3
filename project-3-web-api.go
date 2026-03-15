package main

import (
	"github.com/aws/jsii-runtime-go"

	"github.com/aws/aws-cdk-go/awscdk/v2"
	apigateway "github.com/aws/aws-cdk-go/awscdk/v2/awsapigateway"
	ec2 "github.com/aws/aws-cdk-go/awscdk/v2/awsec2"
	eks "github.com/aws/aws-cdk-go/awscdk/v2/awseksv2"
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

	cluster := eks.NewCluster(stack, jsii.String("InventoryEksCluster"), &eks.ClusterProps{
		Vpc:                                     vpc,
		DefaultCapacityType:                     eks.DefaultCapacityType_NODEGROUP,
		DefaultCapacity:                         jsii.Number(2),
		Version:                                 eks.KubernetesVersion_V1_31(),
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

	// Workloads/manifests are applied from k8s/base via kubectl/kustomize.
	// Keeping stack synth independent from kubectl provider layer compatibility.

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
